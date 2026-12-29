// Package apphelper is the privileged half of app monitoring. The agent itself has
// no rights to read Docker or the journal, and access to Docker is as good as root.
// This separate process holds that access and answers three fixed questions on a Unix
// socket that only the agent can open. It takes no commands, paths or Docker requests
// from it, changes nothing on the server, and has no network.
package apphelper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/vpsmon/vpsmonlib/apps"
)

const (
	SocketPath = "/run/vpsagent-apps/apps.sock"

	SourceOK          = "ok"
	SourceUnavailable = "unavailable"

	keptEvents       = 500 // Enough for a long Cloud outage or a crash loop.
	maxEventsPerRead = 100
	maxConnections   = 4
	snapshotInterval = 30 * time.Second
	journalInterval  = 5 * time.Second
	retryDelay       = 5 * time.Second
	keptLogs         = 20
	keptLogsPerApp   = 3 // So that one crash loop does not push out the others.
	logWait          = 15 * time.Second

	// What happened while an update restarted the helper is read again. Events keep
	// their ID, so the agent recognizes one it already has. For Docker, reading starts earlier
	// than that: an exit is only a crash when no stop signal came before it.
	restartOverlap = 15 * time.Second
	stopSignals    = 10 * time.Minute
)

// Snapshot is the answer to /v1/apps.
type Snapshot struct {
	// Instance changes when the helper restarts, which also restarts Seq.
	Instance string `json:"instance"`
	// At is when the older of the two sources was read.
	At      time.Time         `json:"at"`
	Sources map[string]string `json:"sources"`
	Apps    []apps.App        `json:"apps"`
}

type Event struct {
	Seq uint64 `json:"seq"`
	apps.Event
}

// Events is the answer to /v1/events?after=SEQ, oldest first. More is set when
// another request will return the rest.
type Events struct {
	Instance string  `json:"instance"`
	Events   []Event `json:"events"`
	More     bool    `json:"more"`
}

// Log is the answer to /v1/logs?event=ID.
type Log struct {
	Text string `json:"text"`
}

// failureLog is what an app wrote before one failure. It is read right away, because
// an app that restarts soon fills its log with other lines, and because the agent
// must not be able to follow the log of a working app.
type failureLog struct {
	event Event
	done  chan struct{} // Closed when text and err are set.
	text  string
	err   error
}

type dockerSource interface {
	Apps(context.Context) ([]apps.App, error)
	Watch(context.Context, time.Time, func(apps.Event)) (time.Time, error)
	Logs(context.Context, string) (string, error)
}

type serviceSource interface {
	Services(context.Context) ([]apps.App, error)
	Events(context.Context) ([]apps.Event, error)
	Logs(context.Context, string, time.Time) (string, error)
}

type Helper struct {
	docker   dockerSource
	services serviceSource
	logger   *log.Logger
	instance string

	// Shortened in tests.
	snapshotInterval, journalInterval, retryDelay time.Duration

	// Closed when Docker first said what is running.
	dockerKnown chan struct{}
	// The systemd reader handles one call at a time.
	systemd sync.Mutex

	mu         sync.Mutex
	containers []apps.App
	units      []apps.App
	// When reading each of them began. What happened later may be missing from it.
	containersAt, unitsAt time.Time
	sources               map[string]string
	events                []Event
	seq                   uint64
	logs                  []*failureLog // Newest last.
	unread                chan *failureLog
}

func New() *Helper {
	services := apps.NewSystemd()
	services.StartAt(time.Now().Add(-restartOverlap))
	return newHelper(apps.NewDocker(apps.DefaultDockerSocket), services)
}

func newHelper(docker dockerSource, services serviceSource) *Helper {
	id := make([]byte, 16)
	rand.Read(id) // Never fails.
	return &Helper{
		docker: docker, services: services, logger: log.Default(), instance: hex.EncodeToString(id),
		snapshotInterval: snapshotInterval, journalInterval: journalInterval, retryDelay: retryDelay,
		dockerKnown: make(chan struct{}), sources: map[string]string{}, unread: make(chan *failureLog, keptLogs),
	}
}

// Run serves the socket until ctx ends. ready is called once it accepts requests.
func (h *Helper) Run(ctx context.Context, socket string, ready func()) error {
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The unit's group and umask decide who may connect.
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Go(func() { h.watchDocker(ctx) })
	workers.Go(func() { h.followContainers(ctx) })
	workers.Go(func() { h.followServices(ctx) })
	workers.Go(func() { h.readLogs(ctx) })
	server := &http.Server{
		Handler: h.handler(), ErrorLog: h.logger, MaxHeaderBytes: 4 << 10,
		ReadTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 10 * time.Second,
	}
	workers.Go(func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		server.Shutdown(stop)
		server.Close()
	})
	ready()
	err = server.Serve(&limitedListener{Listener: listener, slots: make(chan struct{}, maxConnections)})
	cancel()
	workers.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func pause(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// setSource records whether a source works, and logs only changes. A server
// without Docker is normal.
func (h *Helper) setSource(name string, err error) {
	state := SourceOK
	if err != nil {
		state = SourceUnavailable
	}
	h.mu.Lock()
	changed := h.sources[name] != state
	h.sources[name] = state
	h.mu.Unlock()
	if changed && err != nil {
		h.logger.Printf("vpsagent apps: %s: %v", name, err)
	} else if changed {
		h.logger.Printf("vpsagent apps: reading %s", name)
	}
}

func (h *Helper) followContainers(ctx context.Context) {
	known := sync.OnceFunc(func() { close(h.dockerKnown) })
	for {
		began := time.Now().UTC()
		containers, err := h.docker.Apps(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			h.mu.Lock()
			h.containers, h.containersAt = containers, began
			h.mu.Unlock()
			known()
		}
		h.setSource("docker", err)
		if !pause(ctx, h.snapshotInterval) {
			return
		}
	}
}

// watchDocker waits until it is known what is running, so that the first deploy is
// recognized as one.
func (h *Helper) watchDocker(ctx context.Context) {
	oldest := time.Now().Add(-restartOverlap)
	since := oldest.Add(-stopSignals)
	select {
	case <-ctx.Done():
		return
	case <-h.dockerKnown:
	}
	for failed := false; ; {
		var err error
		started := time.Now()
		since, err = h.docker.Watch(ctx, since, func(event apps.Event) {
			// Old events come right away. Do not hide new ones when the clock is set back.
			if time.Since(started) < time.Minute && event.At.Before(oldest) {
				return
			}
			h.add(event)
		})
		if ctx.Err() != nil {
			return
		}
		// Docker ends the stream when it restarts. Report only a repeated failure.
		again := time.Since(started) < h.retryDelay
		if err != nil && again && !failed {
			h.logger.Printf("vpsagent apps: docker events: %v", err)
		}
		failed = err != nil && again
		if !pause(ctx, h.retryDelay) {
			return
		}
	}
}

func (h *Helper) followServices(ctx context.Context) {
	// Events are reported only for services that are known. How a service that ended
	// earlier is shown depends on its events, so nothing is stored yet.
	h.systemd.Lock()
	h.services.Services(ctx)
	h.systemd.Unlock()
	var snapshot time.Time
	for {
		// In this order: how a service ended decides what its state means.
		h.systemd.Lock()
		events, err := h.services.Events(ctx)
		h.systemd.Unlock()
		for _, event := range events {
			h.add(event)
		}
		if ctx.Err() == nil && err == nil && time.Since(snapshot) >= h.snapshotInterval {
			var units []apps.App
			h.systemd.Lock()
			began := time.Now()
			units, err = h.services.Services(ctx)
			h.systemd.Unlock()
			if err == nil {
				snapshot = began
				h.mu.Lock()
				h.units, h.unitsAt = units, began.UTC()
				h.mu.Unlock()
			}
		}
		if ctx.Err() == nil {
			h.setSource("systemd", err)
		}
		if !pause(ctx, h.journalInterval) {
			return
		}
	}
}

func (h *Helper) add(event apps.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if slices.ContainsFunc(h.events, func(known Event) bool { return known.ID == event.ID }) {
		return // Docker repeats some when the connection is made again.
	}
	h.seq++
	added := Event{Seq: h.seq, Event: event}
	h.events = append(h.events, added)
	if explains(event.Type) {
		h.keepLog(added)
	}
	if extra := len(h.events) - keptEvents; extra > 0 {
		h.events = slices.Delete(h.events, 0, extra)
	}
}

// keepLog has the log of a failure read, unless one of the same app is still waiting:
// a crash loop can bring several failures at once.
func (h *Helper) keepLog(event Event) {
	var same []int
	for i, entry := range h.logs {
		if entry.event.Key != event.Key {
			continue
		}
		same = append(same, i)
		select {
		case <-entry.done:
		default:
			return
		}
	}
	entry := &failureLog{event: event, done: make(chan struct{})}
	select {
	case h.unread <- entry:
	default: // Too many apps fail at once. Their logs are not worth the load.
		return
	}
	if len(same) >= keptLogsPerApp {
		h.logs = slices.Delete(h.logs, same[0], same[0]+1)
	} else if len(h.logs) >= keptLogs {
		h.logs = slices.Delete(h.logs, 0, 1)
	}
	h.logs = append(h.logs, entry)
}

func (h *Helper) readLogs(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case entry := <-h.unread:
			if entry.event.ContainerID != "" {
				entry.text, entry.err = h.docker.Logs(ctx, entry.event.ContainerID)
			} else {
				h.systemd.Lock()
				entry.text, entry.err = h.services.Logs(ctx, entry.event.Unit, entry.event.At)
				h.systemd.Unlock()
			}
			if entry.err != nil && ctx.Err() == nil {
				h.logger.Printf("vpsagent apps: log of %s: %v", entry.event.Key, entry.err)
			}
			close(entry.done)
		}
	}
}

func (h *Helper) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/apps", func(w http.ResponseWriter, _ *http.Request) {
		h.mu.Lock()
		answer := Snapshot{Instance: h.instance, Sources: maps.Clone(h.sources), Apps: []apps.App{}}
		// Do not present what a broken source said earlier as current.
		if answer.Sources["docker"] == SourceOK {
			answer.Apps, answer.At = append(answer.Apps, h.containers...), h.containersAt
		}
		if answer.Sources["systemd"] == SourceOK {
			answer.Apps = append(answer.Apps, h.units...)
			if answer.At.IsZero() || h.unitsAt.Before(answer.At) {
				answer.At = h.unitsAt
			}
		}
		h.mu.Unlock()
		if len(answer.Sources) < 2 {
			http.Error(w, "still starting", http.StatusServiceUnavailable)
			return
		}
		answerJSON(w, answer)
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		after, err := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		if err != nil {
			http.Error(w, "after must be a number", http.StatusBadRequest)
			return
		}
		h.mu.Lock()
		first := slices.IndexFunc(h.events, func(event Event) bool { return event.Seq > after })
		answer := Events{Instance: h.instance, Events: []Event{}}
		if first >= 0 {
			last := min(len(h.events), first+maxEventsPerRead)
			answer.Events = slices.Clone(h.events[first:last])
			answer.More = last < len(h.events)
		}
		h.mu.Unlock()
		answerJSON(w, answer)
	})
	// Only what was read when an app failed. The agent never names what to read.
	mux.HandleFunc("GET /v1/logs", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("event")
		h.mu.Lock()
		index := slices.IndexFunc(h.logs, func(entry *failureLog) bool { return entry.event.ID == id })
		var entry *failureLog
		if index >= 0 {
			entry = h.logs[index]
		}
		h.mu.Unlock()
		if entry == nil {
			http.Error(w, "no log for this event", http.StatusNotFound)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), logWait)
		defer cancel()
		select {
		case <-ctx.Done():
			http.Error(w, "still reading the log", http.StatusServiceUnavailable)
		case <-entry.done:
			if entry.err != nil {
				http.Error(w, "log unavailable", http.StatusBadGateway)
				return
			}
			answerJSON(w, Log{Text: entry.text})
		}
	})
	return mux
}

// explains reports whether a log helps to understand an event. The log of an app
// that works is nobody's business.
func explains(kind string) bool {
	return kind == apps.EventCrashed || kind == apps.EventOOM || kind == apps.EventUnhealthy
}

func answerJSON(w http.ResponseWriter, answer any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(answer)
}

// limitedListener accepts a few connections at a time; others wait.
type limitedListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	l.slots <- struct{}{}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitedConn{Conn: conn, release: sync.OnceFunc(func() { <-l.slots })}, nil
}

type limitedConn struct {
	net.Conn
	release func()
}

func (c *limitedConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

// WaitUntilReplaced returns when the program at path is no longer the running one.
// After an update or a rollback, systemd then starts the helper from the new file.
// The updater does not have to know about the helper.
func WaitUntilReplaced(ctx context.Context, running, path string, interval time.Duration) {
	original, err := os.Stat(running)
	if err != nil {
		return
	}
	for pause(ctx, interval) {
		// A missing file is the short moment of a replacement.
		if current, err := os.Stat(path); err == nil && !os.SameFile(original, current) {
			return
		}
	}
}
