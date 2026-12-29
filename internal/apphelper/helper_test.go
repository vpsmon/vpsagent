package apphelper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vpsmon/vpsmonlib/apps"
)

type fakeDocker struct {
	down   atomic.Bool
	events chan apps.Event
	reads  atomic.Int32
}

func (f *fakeDocker) Apps(context.Context) ([]apps.App, error) {
	if f.down.Load() {
		return nil, apps.ErrUnavailable
	}
	return []apps.App{{Key: "container:web", Kind: apps.KindContainer, Name: "web", State: apps.StateRunning}}, nil
}

func (f *fakeDocker) Watch(ctx context.Context, since time.Time, report func(apps.Event)) (time.Time, error) {
	for {
		select {
		case <-ctx.Done():
			return since, ctx.Err()
		case event := <-f.events:
			report(event)
		}
	}
}

func (f *fakeDocker) Logs(_ context.Context, id string) (string, error) {
	return fmt.Sprintf("read %d of %s", f.reads.Add(1), id), nil
}

type fakeServices struct {
	busy    atomic.Bool
	crashes atomic.Int32
	loop    bool // Report another crash on every call.
}

func (f *fakeServices) call() func() {
	if !f.busy.CompareAndSwap(false, true) {
		panic("systemd was read by two calls at once")
	}
	time.Sleep(time.Millisecond)
	return func() { f.busy.Store(false) }
}

func (f *fakeServices) Services(context.Context) ([]apps.App, error) {
	defer f.call()()
	return []apps.App{{Key: "systemd:nginx.service", Kind: apps.KindService, Name: "nginx", State: apps.StateRunning}}, nil
}

func (f *fakeServices) Events(context.Context) ([]apps.Event, error) {
	defer f.call()()
	n := f.crashes.Add(1)
	if n > 1 && !f.loop {
		return nil, nil
	}
	return []apps.Event{{ID: fmt.Sprint("unit-", n), At: time.Now(), Key: "systemd:nginx.service", Type: apps.EventCrashed, Unit: "nginx.service"}}, nil
}

func (f *fakeServices) Logs(context.Context, string, time.Time) (string, error) {
	defer f.call()()
	time.Sleep(5 * time.Millisecond)
	return "bind failed", nil
}

type running struct {
	socket string
	docker *fakeDocker
	client *http.Client
	stop   func() error
}

func start(t *testing.T) *running { return startWith(t, &fakeServices{}) }

func startWith(t *testing.T, services *fakeServices) *running {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "apps") // Socket paths are short.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	r := &running{socket: filepath.Join(dir, "apps.sock"), docker: &fakeDocker{events: make(chan apps.Event)}}
	h := newHelper(r.docker, services)
	h.logger = log.New(io.Discard, "", 0)
	h.snapshotInterval, h.journalInterval, h.retryDelay = 5*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done, ready := make(chan error, 1), make(chan struct{})
	go func() { done <- h.Run(ctx, r.socket, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	r.client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", r.socket)
	}}}
	r.stop = func() error { r.client.CloseIdleConnections(); cancel(); return <-done }
	return r
}

func (r *running) get(t *testing.T, path string, out any) int {
	t.Helper()
	res, err := r.client.Get("http://apps" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil && res.StatusCode == http.StatusOK {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return res.StatusCode
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !check(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never happened: ", what)
		}
	}
}

func TestSnapshotDropsWhatABrokenSourceSaid(t *testing.T) {
	r := start(t)
	defer r.stop()
	var got Snapshot
	eventually(t, "both sources", func() bool { return r.get(t, "/v1/apps", &got) == 200 && len(got.Apps) == 2 })
	if got.Sources["docker"] != SourceOK || got.Sources["systemd"] != SourceOK || got.Instance == "" || got.At.IsZero() {
		t.Fatalf("%+v", got)
	}
	r.docker.down.Store(true)
	eventually(t, "docker unavailable", func() bool {
		got = Snapshot{}
		return r.get(t, "/v1/apps", &got) == 200 && got.Sources["docker"] == SourceUnavailable
	})
	if len(got.Apps) != 1 || got.Apps[0].Name != "nginx" || got.Sources["systemd"] != SourceOK {
		t.Fatalf("%+v", got)
	}
}

// What started after a list was read is missing from it, so its time is from before.
func TestTheSnapshotIsAsOldAsItsOldestPart(t *testing.T) {
	h := newHelper(&fakeDocker{}, &fakeServices{})
	old, recent := time.Now().Add(-time.Minute).UTC(), time.Now().UTC()
	h.containersAt, h.unitsAt = old, recent
	at := func(docker, systemd string) time.Time {
		h.sources = map[string]string{"docker": docker, "systemd": systemd}
		response := httptest.NewRecorder()
		h.handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/apps", nil))
		var got Snapshot
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got.At
	}
	if !at(SourceOK, SourceOK).Equal(old) || !at(SourceUnavailable, SourceOK).Equal(recent) || !at(SourceOK, SourceUnavailable).Equal(old) {
		t.Fatal("wrong time")
	}
}

func TestEventsArePagedAndForgotten(t *testing.T) {
	r := start(t)
	defer r.stop()
	eventually(t, "the service crash", func() bool {
		var got Events
		return r.get(t, "/v1/events?after=0", &got) == 200 && len(got.Events) == 1
	})
	const total = keptEvents + 50
	for i := range total {
		event := apps.Event{ID: fmt.Sprint("e", i), At: time.Now(), Key: "container:web", Type: apps.EventStarted}
		r.docker.events <- event
		r.docker.events <- event // Repeated after a reconnect.
	}
	var last uint64
	eventually(t, "the last event", func() bool {
		var got Events
		r.get(t, fmt.Sprintf("/v1/events?after=%d", total), &got)
		return len(got.Events) >= 1 && got.Events[0].Seq == total+1
	})
	count := 0
	for more := true; more; {
		var got Events
		if status := r.get(t, fmt.Sprintf("/v1/events?after=%d", last), &got); status != 200 {
			t.Fatal(status)
		}
		for _, event := range got.Events {
			if last != 0 && event.Seq != last+1 {
				t.Fatalf("%d follows %d", event.Seq, last)
			}
			last = event.Seq
			count++
		}
		more = got.More
	}
	if count != keptEvents {
		t.Fatalf("%d events kept", count)
	}
}

func TestLogsOnlyForAKnownFailure(t *testing.T) {
	r := start(t)
	defer r.stop()
	eventually(t, "the service crash", func() bool {
		var got Log
		return r.get(t, "/v1/logs?event=unit-1", &got) == 200 && got.Text == "bind failed"
	})
	id := strings.Repeat("ab", 32)
	r.docker.events <- apps.Event{ID: "ok", At: time.Now(), Type: apps.EventStarted, ContainerID: id}
	r.docker.events <- apps.Event{ID: "crash", At: time.Now(), Type: apps.EventCrashed, ContainerID: id}
	var got Log
	eventually(t, "the container crash", func() bool { return r.get(t, "/v1/logs?event=crash", &got) == 200 })
	// Asking again must not show what the app wrote since.
	r.get(t, "/v1/logs?event=crash", &got)
	if got.Text != "read 1 of "+id {
		t.Fatal(got)
	}
	for _, path := range []string{"/v1/logs?event=ok", "/v1/logs?event=" + id, "/v1/logs?event=", "/v1/logs", "/v1/logs?event=../../etc/passwd", "/containers/json", "/"} {
		if status := r.get(t, path, nil); status != http.StatusNotFound {
			t.Errorf("%s: %d", path, status)
		}
	}
	res, err := r.client.Post("http://apps/v1/apps", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Error("POST: ", res.StatusCode)
	}
	if status := r.get(t, "/v1/events?after=-1", nil); status != http.StatusBadRequest {
		t.Error("bad position: ", status)
	}
}

func TestOldFailuresLoseTheirLogs(t *testing.T) {
	r := start(t)
	defer r.stop()
	for i := range keptLogs + 5 {
		r.docker.events <- apps.Event{ID: fmt.Sprint("c", i), At: time.Now(), Key: fmt.Sprint("app", i), Type: apps.EventCrashed, ContainerID: "id"}
		eventually(t, "the log", func() bool { return r.get(t, fmt.Sprintf("/v1/logs?event=c%d", i), nil) == 200 })
	}
	if status := r.get(t, "/v1/logs?event=c0", nil); status != http.StatusNotFound {
		t.Fatal(status)
	}
}

func TestACrashLoopDoesNotPushOutOtherLogs(t *testing.T) {
	r := start(t)
	defer r.stop()
	crash := func(id, key string) {
		r.docker.events <- apps.Event{ID: id, At: time.Now(), Key: key, Type: apps.EventCrashed, ContainerID: "id"}
		eventually(t, "the log", func() bool { return r.get(t, "/v1/logs?event="+id, nil) == 200 })
	}
	crash("other", "other")
	for i := range keptLogs * 2 {
		crash(fmt.Sprint("loop", i), "loop")
	}
	if status := r.get(t, "/v1/logs?event=other", nil); status != 200 {
		t.Fatal(status)
	}
	if status := r.get(t, "/v1/logs?event=loop0", nil); status != http.StatusNotFound {
		t.Fatal(status)
	}
}

// The systemd reader is not safe for two calls at once. The fake panics on that.
func TestLogsAreNotReadDuringAnotherSystemdCall(t *testing.T) {
	services := &fakeServices{loop: true}
	r := startWith(t, services)
	defer r.stop()
	eventually(t, "many crashes", func() bool { return services.crashes.Load() > 100 })
}

func TestEventsFromBeforeTheHelperStartedAreNotReported(t *testing.T) {
	r := start(t)
	defer r.stop()
	r.docker.events <- apps.Event{ID: "old", At: time.Now().Add(-restartOverlap - time.Minute), Type: apps.EventStopped}
	r.docker.events <- apps.Event{ID: "new", At: time.Now(), Type: apps.EventStarted}
	eventually(t, "the new event", func() bool {
		var got Events
		r.get(t, "/v1/events?after=0", &got)
		return slices.ContainsFunc(got.Events, func(event Event) bool {
			if event.ID == "old" {
				t.Fatal("reported an old event")
			}
			return event.ID == "new"
		})
	})
}

func TestOnlyAFewClientsAtOnce(t *testing.T) {
	r := start(t)
	defer r.stop()
	for range maxConnections {
		conn, err := net.Dial("unix", r.socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	time.Sleep(50 * time.Millisecond) // Until the helper accepted them.
	r.client.Timeout = time.Second
	if res, err := r.client.Get("http://apps/v1/apps"); err == nil {
		res.Body.Close()
		t.Fatal("one client too many was served")
	}
}

func TestBadClientsDoNotStopTheHelper(t *testing.T) {
	r := start(t)
	defer r.stop()
	send := func(text string) (net.Conn, string) {
		conn, err := net.Dial("unix", r.socket)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		io.WriteString(conn, text)
		line, _ := bufio.NewReader(conn).ReadString('\n')
		return conn, line
	}
	for text, want := range map[string]string{
		"\x00\x01garbage\r\n\r\n": "HTTP/1.1 400",
		"GET /v1/apps HTTP/1.1\r\nHost: a\r\nX: " + strings.Repeat("a", 1<<20) + "\r\n\r\n": "HTTP/1.1 431",
	} {
		conn, line := send(text)
		conn.Close()
		// The helper may close before it read everything, which can lose the answer.
		if line != "" && !strings.HasPrefix(line, want) {
			t.Errorf("%.20q: %q", text, line)
		}
	}
	// Clients that never finish take every connection, but not for long.
	for range maxConnections {
		conn, err := net.Dial("unix", r.socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		io.WriteString(conn, "GET /v1/apps HT")
	}
	r.client.CloseIdleConnections()
	r.client.Timeout = 25 * time.Second
	if status := r.get(t, "/v1/apps", nil); status != 200 {
		t.Fatal(status)
	}
}

func TestStopsAndStartsAgainOnTheSameSocket(t *testing.T) {
	r := start(t)
	conn, err := net.Dial("unix", r.socket) // Still open when it stops.
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	// What a killed helper leaves behind.
	if err := os.WriteFile(r.socket, nil, 0600); err != nil {
		t.Fatal(err)
	}
	h := newHelper(&fakeDocker{}, &fakeServices{})
	ctx, cancel := context.WithCancel(t.Context())
	if err := h.Run(ctx, r.socket, cancel); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestWaitUntilReplaced(t *testing.T) {
	dir := t.TempDir()
	path, running := filepath.Join(dir, "vpsagent"), filepath.Join(dir, "running")
	os.WriteFile(path, []byte("old"), 0755)
	if err := os.Link(path, running); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { WaitUntilReplaced(t.Context(), running, path, time.Millisecond); close(done) }()
	os.Remove(path)
	select {
	case <-done:
		t.Fatal("stopped while the program was being replaced")
	case <-time.After(30 * time.Millisecond):
	}
	os.WriteFile(filepath.Join(dir, "new"), []byte("new"), 0755)
	os.Rename(filepath.Join(dir, "new"), path)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not notice the new program")
	}
}
