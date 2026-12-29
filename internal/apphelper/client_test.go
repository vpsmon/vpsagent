package apphelper

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vpsmon/vpsmonlib/apps"
)

func TestClientAndHelperAgree(t *testing.T) {
	r := start(t)
	client := NewClient(r.socket)
	eventually(t, "an answer", func() bool {
		snapshot, err := client.Apps(t.Context())
		return err == nil && len(snapshot.Apps) == 2 && snapshot.Sources["docker"] == SourceOK
	})
	r.docker.events <- apps.Event{ID: "crash", Key: "container:web", At: time.Now(), Type: apps.EventCrashed, ContainerID: "id"}
	eventually(t, "both events", func() bool {
		events, err := client.Events(t.Context(), 0)
		return err == nil && events.Instance != "" && len(events.Events) == 2
	})
	events, err := client.Events(t.Context(), 1)
	if err != nil || len(events.Events) != 1 || events.Events[0].Seq != 2 {
		t.Fatalf("%+v %v", events, err)
	}
	if text, err := client.Log(t.Context(), events.Events[0].ID); err != nil || text == "" {
		t.Fatal(text, err)
	}
	if _, err := client.Log(t.Context(), "unknown"); !errors.Is(err, ErrNoLog) {
		t.Fatal(err)
	}
	r.stop()
	if _, err := NewClient(filepath.Join(filepath.Dir(r.socket), "none.sock")).Apps(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
