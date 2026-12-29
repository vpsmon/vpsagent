package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vpsmon/vpsagent/internal/apphelper"
	"github.com/vpsmon/vpsmonlib/apps"
)

type fakeHelper struct {
	err      error
	instance string
	events   []apphelper.Event
	apps     []apps.App
	logged   []string
}

func (f *fakeHelper) Apps(context.Context) (apphelper.Snapshot, error) {
	return apphelper.Snapshot{Instance: f.instance, Sources: map[string]string{"docker": "ok", "systemd": "ok"}, Apps: f.apps}, f.err
}

func (f *fakeHelper) Events(_ context.Context, after uint64) (apphelper.Events, error) {
	first := min(int(after), len(f.events))
	last := min(len(f.events), first+100)
	return apphelper.Events{Instance: f.instance, Events: f.events[first:last], More: last < len(f.events)}, f.err
}

func (f *fakeHelper) Log(_ context.Context, id string) (string, error) {
	f.logged = append(f.logged, id)
	return "log of " + id, f.err
}

func (f *fakeHelper) add(kind string, ids ...string) {
	for _, id := range ids {
		f.events = append(f.events, apphelper.Event{Seq: uint64(len(f.events) + 1), Event: apps.Event{ID: id, Key: "container:web", Type: kind}})
	}
}

type appsFixture struct {
	*testing.T
	*appsUploader
	fake     *fakeHelper
	now      time.Time
	status   int
	logs     string
	retry    string
	received []appsUpload
}

func newAppsFixture(t *testing.T) *appsFixture {
	f := &appsFixture{T: t, now: time.Now(), status: http.StatusNoContent, fake: &fakeHelper{instance: "one", apps: []apps.App{{Key: "container:web", Kind: apps.KindContainer, Name: "web"}}}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var upload appsUpload
		if err := json.Unmarshal(body, &upload); err != nil || r.URL.Path != "/v1/agent/apps" || r.Header.Get("Authorization") != "Bearer test" || len(body) > maxTelemetryBytes {
			t.Errorf("%v: %s, %d bytes", err, r.URL.Path, len(body))
		}
		f.received = append(f.received, upload)
		w.Header().Set(crashLogsHeader, f.logs)
		w.Header().Set("Retry-After", f.retry)
		w.WriteHeader(f.status)
	}))
	t.Cleanup(server.Close)
	c, err := New(Config{URL: server.URL, Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	c.httpClient, c.logger = server.Client(), log.New(io.Discard, "", 0)
	f.appsUploader = &appsUploader{client: c, helper: f.fake, url: c.appsURL}
	return f
}

// pass runs the loop for a while and returns the uploads made in it.
func (f *appsFixture) pass(d time.Duration) []appsUpload {
	f.received = nil
	for end := f.now.Add(d); f.now.Before(end) && !f.stopped; f.now = f.now.Add(appsPollInterval) {
		f.step(f.Context(), f.now)
	}
	return f.received
}

func eventIDs(uploads []appsUpload) []string {
	ids := []string{}
	for _, upload := range uploads {
		for _, event := range upload.Events {
			ids = append(ids, event.ID)
		}
	}
	return ids
}

func TestAppsAreSentEveryMinuteAndCrashesAtOnce(t *testing.T) {
	f := newAppsFixture(t)
	f.fake.add(apps.EventCrashed, "before")
	f.logs = "1"
	first := f.pass(10 * time.Second)
	// The first upload asks whether logs are wanted. The crash follows with its log.
	if len(first) != 2 || len(first[0].Events) != 0 || len(first[1].Events) != 1 || first[1].Events[0].LogTail != "log of before" || first[1].Apps[0].Name != "web" || first[1].Sources["docker"] != "ok" {
		t.Fatalf("%+v", first)
	}
	f.fake.add(apps.EventStarted, "started")
	if got := f.pass(3 * time.Minute); len(got) != 3 || fmt.Sprint(eventIDs(got)) != "[started]" || got[0].Events[0].LogTail != "" {
		t.Fatalf("%+v", got)
	}
	f.pass(appsPollInterval)
	f.fake.add(apps.EventCrashed, "crash")
	if got := f.pass(appsPollInterval); fmt.Sprint(eventIDs(got)) != "[crash]" {
		t.Fatalf("%+v", got)
	}
	// Turned off in Cloud: known from the next answer on.
	f.logs = ""
	f.pass(2 * time.Minute)
	asked := len(f.fake.logged)
	f.fake.add(apps.EventCrashed, "quiet")
	if got := f.pass(appsPollInterval); len(got) != 1 || got[0].Events[0].LogTail != "" || len(f.fake.logged) != asked {
		t.Fatalf("%+v", got)
	}
}

func TestEventsSurviveAnOutageAndAHelperRestart(t *testing.T) {
	f := newAppsFixture(t)
	f.pass(time.Minute)
	f.status = http.StatusInternalServerError
	f.fake.add(apps.EventCrashed, "a", "b")
	if got := f.pass(10 * time.Minute); len(got) < 3 || len(got) > 12 {
		t.Fatalf("%d attempts in ten minutes", len(got))
	}
	// A new helper repeats what it finds and numbers it from 1.
	f.fake.instance, f.fake.events = "two", nil
	f.fake.add(apps.EventCrashed, "b", "c")
	f.pass(time.Minute)
	f.status = http.StatusNoContent
	if got := eventIDs(f.pass(10 * time.Minute)); fmt.Sprint(got) != "[a b c]" {
		t.Fatal(got)
	}
}

func TestTheQueueIsBoundedAndKeepsFailures(t *testing.T) {
	f := newAppsFixture(t)
	f.pass(time.Minute)
	f.status = http.StatusBadGateway
	f.fake.add(apps.EventCrashed, "crash")
	for i := range maxQueuedAppEvents + 150 {
		f.fake.add(apps.EventStarted, fmt.Sprint("s", i))
	}
	f.pass(10 * time.Minute)
	f.status = http.StatusNoContent
	got := f.pass(10 * time.Minute)
	ids := eventIDs(got)
	if len(ids) != maxQueuedAppEvents || ids[0] != "crash" || ids[1] != "s151" || len(got[0].Events) != maxEventsPerUpload {
		t.Fatal(len(ids), ids[:2])
	}
}

func TestAnswersFromCloud(t *testing.T) {
	for _, test := range []struct {
		status, atMost int
		retry          string
		keepsEvents    bool
	}{
		{http.StatusNotFound, 1, "", true},
		{http.StatusPaymentRequired, 6, "", true},
		{http.StatusTooManyRequests, 6, "300", true},
		{http.StatusBadRequest, 30, "", false},
		{http.StatusRequestEntityTooLarge, 30, "", false},
		{http.StatusServiceUnavailable, 10, "", true},
	} {
		f := newAppsFixture(t)
		f.pass(time.Minute)
		f.status, f.retry = test.status, test.retry
		f.fake.add(apps.EventCrashed, "e")
		if got := f.pass(29 * time.Minute); len(got) == 0 || len(got) > test.atMost {
			t.Errorf("HTTP %d: %d requests in half an hour", test.status, len(got))
		}
		f.status = http.StatusNoContent
		if got := eventIDs(f.pass(2 * time.Hour)); (len(got) == 1) != test.keepsEvents {
			t.Errorf("HTTP %d: later %v", test.status, got)
		}
	}
	f := newAppsFixture(t)
	f.status = http.StatusUnauthorized
	if got := f.pass(time.Hour); len(got) != 1 {
		t.Errorf("a refused token was sent %d times", len(got))
	}
}

func TestMonitoringThatIsOffIsReportedOnceAnHour(t *testing.T) {
	f := newAppsFixture(t)
	f.pass(time.Minute)
	f.fake.err = fmt.Errorf("dial: %w", os.ErrNotExist)
	if got := f.pass(30 * time.Second); len(got) != 0 {
		t.Fatal("a restart of the helper is not turning it off")
	}
	got := f.pass(2 * time.Hour)
	if len(got) != 2 || got[0].Sources["docker"] != appsDisabled || got[0].Sources["systemd"] != appsDisabled || len(got[0].Apps) != 0 {
		t.Fatalf("%+v", got)
	}
	f.fake.err = nil
	f.lastSent = f.now // Turned on right after such a report.
	if got := f.pass(2 * appsPollInterval); len(got) != 1 || got[0].Sources["docker"] != "ok" {
		t.Fatalf("%+v", got)
	}
	// Neither of these says anything about the server.
	for _, err := range []error{apphelper.ErrBusy, errors.New("permission denied")} {
		f.fake.err = err
		if got := f.pass(2 * time.Hour); len(got) != 0 {
			t.Fatalf("%v: %+v", err, got)
		}
	}
}

func TestUploadsStayWithinTheLimit(t *testing.T) {
	var list []apps.App
	for i := range 150 {
		app := apps.App{Key: fmt.Sprint("container:c", i), Kind: apps.KindContainer, Name: strings.Repeat("n", 200), Image: strings.Repeat("i", 200)}
		for range 1000 {
			app.Ports = append(app.Ports, apps.Port{HostIP: "0.0.0.0", HostPort: 8080, Protocol: "tcp"})
		}
		list = append(list, app)
	}
	for i := range 60 {
		list = append(list, apps.App{Key: fmt.Sprint("systemd:s", i), Kind: apps.KindService})
	}
	bounded := boundedApps(list)
	services := slices.DeleteFunc(slices.Clone(bounded), func(app apps.App) bool { return app.Kind != apps.KindService })
	if len(bounded) != maxAppsPerUpload || len(services) != 50 || len(bounded[0].Ports) != maxPortsPerApp {
		t.Fatal(len(bounded), len(services))
	}
	if few := boundedApps(list[140:]); len(few) != 70 {
		t.Fatal(len(few))
	}

	upload := appsUpload{Apps: bounded[:10]}
	for i := range maxEventsPerUpload {
		upload.Events = append(upload.Events, appEvent{Event: apps.Event{ID: fmt.Sprint(i)}, LogTail: strings.Repeat("x", 8<<10)})
	}
	payload, sent, err := encodeApps(upload)
	var decoded appsUpload
	if err != nil || len(payload) > maxTelemetryBytes || sent != maxEventsPerUpload || json.Unmarshal(payload, &decoded) != nil {
		t.Fatal(err, len(payload), sent)
	}
	if decoded.Events[0].LogTail != "" || decoded.Events[sent-1].LogTail == "" || len(decoded.Apps[0].Ports) == 0 {
		t.Fatal("log lines go first, the oldest before the newest")
	}
	upload.Apps = bounded
	if payload, sent, err = encodeApps(upload); err != nil || len(payload) > maxTelemetryBytes {
		t.Fatal(err, len(payload), sent)
	}
	if json.Unmarshal(payload, &decoded); len(decoded.Apps) != maxAppsPerUpload {
		t.Fatal(len(decoded.Apps))
	}
}
