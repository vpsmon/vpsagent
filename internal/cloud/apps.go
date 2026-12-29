package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/vpsmon/vpsagent/internal/apphelper"
	"github.com/vpsmon/vpsmonlib/apps"
)

const (
	appsPollInterval = 5 * time.Second
	appsInterval     = time.Minute
	appsUnsupported  = time.Hour // For a Cloud that does not know apps.
	appsOffInterval  = time.Hour
	appsOffAfter     = time.Minute // An update restarts the helper within seconds.

	maxQueuedAppEvents = 200
	maxAppsPerUpload   = 100
	maxEventsPerUpload = 50
	maxPortsPerApp     = 100

	// Failures are sent at once, but a crash loop only often enough to be noticed.
	// Containers without a fixed name are a new app each time, hence the second limit.
	urgentPerApp = 3
	urgentInAll  = 10
	urgentWindow = 10 * time.Minute

	logBudget   = 5 * time.Second // Per step, so that slow logs do not hold back crashes.
	logCall     = 2 * time.Second // So that one slow log does not use it all.
	maxLogTries = 6

	crashLogsHeader = "X-Vpscloud-Crash-Logs"
	appsDisabled    = "disabled"
)

type appsHelper interface {
	Apps(context.Context) (apphelper.Snapshot, error)
	Events(context.Context, uint64) (apphelper.Events, error)
	Log(context.Context, string) (string, error)
}

type appsUpload struct {
	Version int               `json:"version"`
	SentAt  time.Time         `json:"sent_at"`
	Sources map[string]string `json:"sources"`
	Apps    []apps.App        `json:"apps"`
	Events  []appEvent        `json:"events,omitempty"`
}

type appEvent struct {
	apps.Event
	LogTail string `json:"log_tail,omitempty"`

	logTries int // maxLogTries once there is an answer.
}

func (e appEvent) failure() bool {
	return e.Type == apps.EventCrashed || e.Type == apps.EventOOM || e.Type == apps.EventUnhealthy
}

// appsUploader sends apps and their events. It has its own loop and backoff, so that
// nothing here delays the metrics.
type appsUploader struct {
	client *Client
	helper appsHelper
	url    string

	instance string // The helper's, which numbers its events from 1.
	after    uint64
	queue    []appEvent // Not accepted by Cloud yet, oldest first.

	answered  bool // Cloud has said whether it wants crash logs.
	crashLogs bool

	missingSince time.Time // The helper has no socket: monitoring is off.
	sentOff      time.Time
	lastSent     time.Time
	nextAttempt  time.Time
	failures     int
	urgent       map[string][]time.Time // When failures of an app were sent.
	urgentAll    []time.Time            // When any were, between two regular uploads.
	accepted     bool                   // Cloud knows apps.
	helperFailed bool
	stopped      bool
}

// StartApps reports the server's containers and services while app monitoring is on.
func (c *Client) StartApps(ctx context.Context) {
	u := &appsUploader{client: c, helper: apphelper.NewClient(apphelper.SocketPath), url: c.appsURL}
	go func() {
		ticker := time.NewTicker(appsPollInterval)
		defer ticker.Stop()
		for !u.stopped {
			u.step(ctx, time.Now())
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (u *appsUploader) step(ctx context.Context, now time.Time) {
	if err := u.collect(ctx); err != nil {
		u.helperError(ctx, now, err)
		return
	}
	if !u.missingSince.IsZero() && now.Sub(u.missingSince) >= appsOffAfter {
		// It was just turned on. Send the first list now, and ask about logs again.
		u.lastSent, u.nextAttempt = time.Time{}, time.Time{}
		u.forgetPermission()
	}
	u.missingSince, u.sentOff = time.Time{}, time.Time{}
	if now.Before(u.nextAttempt) || !u.due(now) {
		return
	}
	snapshot, err := u.helper.Apps(ctx)
	if err != nil {
		u.helperError(ctx, now, err)
		return
	}
	if u.helperFailed {
		u.helperFailed = false
		u.client.logger.Print("vpsagent: reading apps again")
	}
	upload := appsUpload{Sources: snapshot.Sources, Apps: boundedApps(snapshot.Apps)}
	if u.answered { // Until then it is unknown whether logs may be sent with them.
		for _, event := range u.queue {
			// Cloud ignores what happened to an app it does not know. The next list has it.
			early := !event.failure() && event.At.After(snapshot.At) && !slices.ContainsFunc(snapshot.Apps, func(app apps.App) bool { return app.Key == event.Key })
			if !early && !u.waitsForLog(event) && len(upload.Events) < maxEventsPerUpload {
				upload.Events = append(upload.Events, event)
			}
		}
	}
	u.send(ctx, now, upload)
}

// due reports whether it is time for the next list, or something happened that should
// not wait for it.
func (u *appsUploader) due(now time.Time) bool {
	if u.lastSent.IsZero() || now.Sub(u.lastSent) >= appsInterval {
		return true
	}
	if !u.answered {
		return false
	}
	old := func(at time.Time) bool { return now.Sub(at) >= urgentWindow }
	if u.urgentAll = slices.DeleteFunc(u.urgentAll, old); len(u.urgentAll) >= urgentInAll {
		return false
	}
	for key, times := range u.urgent {
		if times = slices.DeleteFunc(times, old); len(times) == 0 {
			delete(u.urgent, key)
		} else {
			u.urgent[key] = times
		}
	}
	return slices.ContainsFunc(u.queue, func(event appEvent) bool {
		return event.failure() && !u.waitsForLog(event) && len(u.urgent[event.Key]) < urgentPerApp
	})
}

func (u *appsUploader) waitsForLog(event appEvent) bool {
	return u.crashLogs && event.failure() && event.logTries < maxLogTries
}

// forgetPermission stops sending logs until Cloud allows them again.
func (u *appsUploader) forgetPermission() {
	u.answered, u.crashLogs = false, false
	u.dropLogs()
}

func (u *appsUploader) dropLogs() {
	for i := range u.queue {
		u.queue[i].LogTail, u.queue[i].logTries = "", 0
	}
}

// collect moves new events from the helper to the queue.
func (u *appsUploader) collect(ctx context.Context) error {
	for range 20 { // More than the helper keeps.
		events, err := u.helper.Events(ctx, u.after)
		if err != nil {
			return err
		}
		if events.Instance != u.instance {
			// It restarted. Read from its first event. Cloud ignores repeated ones.
			reread := u.after != 0
			u.instance, u.after = events.Instance, 0
			if reread {
				continue
			}
		}
		for _, event := range events.Events {
			u.after = event.Seq
			if !slices.ContainsFunc(u.queue, func(queued appEvent) bool { return queued.ID == event.ID }) {
				u.queue = append(u.queue, appEvent{Event: event.Event})
			}
		}
		if !events.More {
			break
		}
	}
	for len(u.queue) > maxQueuedAppEvents { // Failures matter most.
		oldest := max(0, slices.IndexFunc(u.queue, func(e appEvent) bool { return !e.failure() }))
		u.queue = slices.Delete(u.queue, oldest, oldest+1)
	}
	for i, started := 0, time.Now(); i < len(u.queue) && time.Since(started) < logBudget; i++ {
		event := &u.queue[i]
		if !u.waitsForLog(*event) {
			continue
		}
		call, cancel := context.WithTimeout(ctx, logCall)
		text, err := u.helper.Log(call, event.ID)
		cancel()
		if errors.Is(err, apphelper.ErrBusy) || errors.Is(err, context.DeadlineExceeded) {
			event.logTries++
			continue
		}
		event.LogTail, event.logTries = text, maxLogTries // The event counts without it.
	}
	return nil
}

// helperError reports to Cloud that app monitoring is off, so that the dashboard can
// tell that from an agent that is too old. Other problems are only logged.
func (u *appsUploader) helperError(ctx context.Context, now time.Time, err error) {
	if ctx.Err() != nil || errors.Is(err, apphelper.ErrBusy) {
		return
	}
	if !errors.Is(err, os.ErrNotExist) {
		if !u.helperFailed {
			u.client.logger.Printf("vpsagent: cannot read apps: %v", err)
		}
		u.helperFailed = true
		return
	}
	if u.missingSince.IsZero() {
		u.missingSince = now
	}
	if now.Sub(u.missingSince) < appsOffAfter || now.Before(u.nextAttempt) || !u.sentOff.IsZero() && now.Sub(u.sentOff) < appsOffInterval {
		return
	}
	u.queue = nil
	if u.send(ctx, now, appsUpload{Sources: map[string]string{"docker": appsDisabled, "systemd": appsDisabled}, Apps: []apps.App{}}) {
		u.sentOff = now
	}
}

func (u *appsUploader) send(ctx context.Context, now time.Time, upload appsUpload) bool {
	upload.Version, upload.SentAt = 1, time.Now().UTC()
	payload, sent, err := encodeApps(upload)
	if err != nil {
		u.client.logger.Printf("vpsagent: apps upload: %v", err)
		u.nextAttempt = now.Add(appsInterval)
		return false
	}
	crashLogs, err := u.post(ctx, payload)
	if err == nil {
		if u.failures > 0 {
			u.client.logger.Print("vpsagent: apps uploads recovered")
		}
		if now.Sub(u.lastSent) < appsInterval {
			u.urgentAll = append(u.urgentAll, now)
		}
		u.failures, u.nextAttempt, u.lastSent = 0, time.Time{}, now
		u.answered, u.accepted, u.crashLogs = true, true, crashLogs
		if !crashLogs {
			u.dropLogs()
		}
		u.sent(now, upload.Events[:sent])
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	u.failures++
	var status *responseError
	errors.As(err, &status)
	delay := retryDelay(DefaultInterval, u.failures, status)
	switch {
	case status == nil:
	case status.statusCode == http.StatusUnauthorized || status.statusCode == http.StatusForbidden:
		u.stopped = true // The metrics loop says why.
		return false
	case status.statusCode == http.StatusNotFound && !u.accepted:
		// This Cloud does not know apps, or not for this workspace. That is normal.
		u.failures, u.nextAttempt = 0, now.Add(appsUnsupported)
		return false
	case status.statusCode == http.StatusNotFound || status.statusCode == http.StatusPaymentRequired:
		u.forgetPermission()
	}
	if u.failures == 1 {
		u.client.logger.Printf("vpsagent: apps upload failed: %v", err)
	}
	u.nextAttempt = now.Add(delay)
	return false
}

// sent removes accepted events from the queue.
func (u *appsUploader) sent(now time.Time, events []appEvent) {
	failed := map[string]bool{}
	for _, event := range events {
		if event.failure() {
			failed[event.Key] = true
		}
	}
	for key := range failed {
		if u.urgent == nil {
			u.urgent = map[string][]time.Time{}
		}
		u.urgent[key] = append(u.urgent[key], now)
	}
	u.queue = slices.DeleteFunc(u.queue, func(queued appEvent) bool {
		return slices.ContainsFunc(events, func(event appEvent) bool { return event.ID == queued.ID })
	})
}

func (u *appsUploader) post(ctx context.Context, payload []byte) (crashLogs bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.url, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+u.client.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := u.client.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false, &responseError{statusCode: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	return resp.Header.Get(crashLogsHeader) == "1", nil
}

// boundedApps keeps within Cloud's limits. The helper lists what runs first.
func boundedApps(list []apps.App) []apps.App {
	result := make([]apps.App, 0, min(len(list), maxAppsPerUpload))
	// Containers come before services. Neither may push out all of the other.
	services := 0
	for _, app := range list {
		if app.Kind == apps.KindService {
			services++
		}
	}
	room := map[string]int{apps.KindService: min(services, max(maxAppsPerUpload/2, maxAppsPerUpload-(len(list)-services)))}
	room[apps.KindContainer] = maxAppsPerUpload - room[apps.KindService]
	for _, app := range list {
		if room[app.Kind] <= 0 {
			continue
		}
		room[app.Kind]--
		app.Ports = app.Ports[:min(len(app.Ports), maxPortsPerApp)]
		result = append(result, app)
	}
	return result
}

// encodeApps fits an upload into Cloud's limit and returns how many events it kept.
// Log lines go first, then ports, then the newest events, which follow in the next upload.
func encodeApps(upload appsUpload) (payload []byte, events int, err error) {
	for {
		payload, err = json.Marshal(upload)
		if err != nil || len(payload) <= maxTelemetryBytes {
			return payload, len(upload.Events), err
		}
		logged := slices.IndexFunc(upload.Events, func(e appEvent) bool { return e.LogTail != "" })
		switch {
		case logged >= 0:
			upload.Events[logged].LogTail = ""
		case slices.ContainsFunc(upload.Apps, func(app apps.App) bool { return len(app.Ports) > 0 }):
			for i := range upload.Apps {
				upload.Apps[i].Ports = nil
			}
		case len(upload.Events) > 0:
			upload.Events = upload.Events[:len(upload.Events)-1]
		default:
			return nil, 0, fmt.Errorf("%d apps exceed Cloud's limit", len(upload.Apps))
		}
	}
}
