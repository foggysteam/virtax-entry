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
	}
	Config struct {
		Tty          bool
		StopSignal   string
		ExposedPorts map[string]struct{}
	}
	Mounts          []mount
	ResolvConfPath  string
	NetworkSettings struct {
		Ports    map[string][]struct{ HostIp, HostPort string }
		Networks map[string]struct {
			NetworkID, IPAddress string
			Aliases, DNSNames    []string
		}
	}
	HostConfig struct {
		NetworkMode, PidMode, IpcMode, UTSMode, UsernsMode string
		Privileged, AutoRemove                             bool
		Devices, DeviceRequests                            []any
		RestartPolicy                                      restartPolicy
		PortBindings                                       map[string][]struct{ HostIp string }
	}
}

type mount struct {
	Source, Destination string
	RW                  bool
}

var errNotThere = errors.New("the Docker engine")

func engine(ctx context.Context, method, path string, body, into any) error {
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
		return fmt.Errorf("the Docker engine: %s: %s", r.Status, e.Message)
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

func setRestart(ctx context.Context, id string, p restartPolicy) error {
	return engine(ctx, "POST", "/containers/"+id+"/update", map[string]any{"RestartPolicy": p}, nil)
}

func pause(ctx context.Context, id string) error {
	return engine(ctx, "POST", "/containers/"+id+"/pause", nil, nil)
}

func unpause(ctx context.Context, id string) error {
	return engine(ctx, "POST", "/containers/"+id+"/unpause", nil, nil)
}
