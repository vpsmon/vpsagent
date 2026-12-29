package apphelper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

var (
	// ErrBusy means that the answer is not ready yet.
	ErrBusy  = errors.New("the apps service is not ready")
	ErrNoLog = errors.New("no log for this event")
)

// Client asks the helper. A missing socket, os.ErrNotExist, means that app
// monitoring is off or that the helper is just restarting.
type Client struct{ http *http.Client }

func NewClient(socket string) *Client {
	return &Client{&http.Client{Timeout: logWait + 5*time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", socket)
		},
		DisableKeepAlives: true, // The helper serves few connections.
	}}}
}

func (c *Client) Apps(ctx context.Context) (Snapshot, error) {
	var answer Snapshot
	err := c.get(ctx, "/v1/apps", nil, &answer)
	return answer, err
}

// Events returns the events after a sequence number, which belongs to one instance.
func (c *Client) Events(ctx context.Context, after uint64) (Events, error) {
	var answer Events
	err := c.get(ctx, "/v1/events", url.Values{"after": {strconv.FormatUint(after, 10)}}, &answer)
	return answer, err
}

// Log returns what an app wrote before the failure that an event reports.
func (c *Client) Log(ctx context.Context, eventID string) (string, error) {
	var answer Log
	err := c.get(ctx, "/v1/logs", url.Values{"event": {eventID}}, &answer)
	return answer.Text, err
}

func (c *Client) get(ctx context.Context, path string, query url.Values, answer any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://apps"+path+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(answer)
	case http.StatusServiceUnavailable:
		return ErrBusy
	case http.StatusNotFound, http.StatusBadGateway:
		return ErrNoLog
	}
	return fmt.Errorf("apps service returned HTTP %d", res.StatusCode)
}
