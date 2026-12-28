// Package mover is the side of a move that runs on the old host, where the container is.
package mover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// docker speaks to the engine directly: starting its command line costs tens of milliseconds, some of them while the
// container stands still.
var docker = &http.Client{Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", "/var/run/docker.sock")
	},
}}

type restartPolicy struct {
	Name              string
	MaximumRetryCount int
}

type inspected struct {
	ID    string `json:"Id"`
	Name  string
	State struct {
		Running, Paused, Restarting bool
		Pid, ExitCode               int
		Error                       string
		StartedAt                   time.Time
	}
	Config struct {
		Tty          bool
		StopSignal   string
		ExposedPorts map[string]struct{}
		Labels       map[string]string
	}
	Mounts          []mount
	ResolvConfPath  string
	NetworkSettings struct {
		Ports    map[string][]binding
		Networks map[string]endpoint
	}
	HostConfig struct {
		NetworkMode, PidMode, IpcMode, UTSMode, UsernsMode string
		Privileged, AutoRemove                             bool
		Devices, DeviceRequests                            []any
		RestartPolicy                                      restartPolicy
		PortBindings                                       map[string][]struct{ HostIp string }
	}
}

// endpoint is a container's place on a network.
type endpoint struct {
	NetworkID, IPAddress     string
	Aliases, DNSNames, Links []string
	DriverOpts               map[string]string
	GwPriority               int
	IPAMConfig               *struct{ IPv4Address string } // what it asked for
}

// on finds a network by its name. Its ID would not do: that of Docker's own bridge changes each time Docker starts.
func (i *inspected) on(network string) endpoint {
	for name, e := range i.NetworkSettings.Networks {
		if name == network || e.NetworkID == network {
			return e
		}
	}
	return endpoint{}
}

type mount struct {
	Source, Destination string
	RW                  bool
}

var (
	errNotThere = errors.New("the Docker engine")
	errUnderWay = errors.New("the Docker engine")
	errRefused  = errors.New("the Docker engine")
)

func engine(ctx context.Context, method, path string, body, into any) error {
	limit := 2 * time.Minute // it may hang, and who only asks can do without
	if method == "GET" {
		limit = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var send io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		send = bytes.NewReader(raw)
	}
	q, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, send)
	if err != nil {
		return err
	}
	q.Header.Set("Content-Type", "application/json")
	r, err := docker.Do(q)
	if err != nil {
		return fmt.Errorf("the Docker engine: %w", err)
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if r.StatusCode >= 300 {
		var e struct{ Message string }
		json.Unmarshal(raw, &e)
		if r.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w: %s", errNotThere, e.Message)
		}
		if r.StatusCode == http.StatusConflict && strings.Contains(e.Message, "already in progress") {
			return fmt.Errorf("%w: %s", errUnderWay, e.Message)
		}
		return fmt.Errorf("%w: %s: %s", errRefused, r.Status, e.Message)
	}
	if into != nil {
		return json.Unmarshal(raw, into)
	}
	return nil
}

func inspect(ctx context.Context, name string) (*inspected, error) {
	var i inspected
	return &i, engine(ctx, "GET", "/containers/"+url.PathEscape(name)+"/json", nil, &i)
}

// discard removes a container, and comes back when it is gone. The engine goes on with a removal when whoever asked for it
// has been killed, and until that is done it refuses to begin another.
func discard(ctx context.Context, name string) error {
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		err := engine(ctx, "DELETE", "/containers/"+name+"?force=true", nil, nil)
		if errors.Is(err, errNotThere) {
			return nil
		}
		if !errors.Is(err, errUnderWay) || time.Now().After(end) {
			return err
		}
	}
}

func setRestart(ctx context.Context, id string, p restartPolicy) error {
	return engine(ctx, "POST", "/containers/"+id+"/update", map[string]any{"RestartPolicy": p}, nil)
}

func pause(ctx context.Context, id string) error {
	return engine(ctx, "POST", "/containers/"+id+"/pause", nil, nil)
}

func unpause(ctx context.Context, id string) error {
	return engine(ctx, "POST", "/containers/"+id+"/unpause", nil, nil)
}
