package mover

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
)

// After a move the original stays in Docker, paused. So Docker keeps its address for it, tells its neighbours its name, and
// leads its ports there. When Docker or this host starts again, that is over: the original does not run any more, its ports
// are closed, its name is unknown, and the first neighbour that starts gets its address.
//
// Then a stand-in takes its place: a container that does nothing, with the same address, names and ports. Docker makes its
// own rules for it, among those of the administrator. The gate gives the packets to the machine, as before, and drops all that
// the stand-in might say. Docker does not start it by itself, because the gate has to be there first.
const standInImage = "transplant-stand-in"

func (c *container) standInName() string { return "transplant-" + c.short() }

// binding is a port of this host that Docker leads to a container (docker run -p).
type binding struct{ HostIp, HostPort string }

// StandIn is all that a stand-in does.
func StandIn() error {
	end := make(chan os.Signal, 1)
	signal.Notify(end, syscall.SIGTERM, syscall.SIGINT)
	<-end
	return nil
}

func (c *container) sameAddresses(i *inspected) bool {
	return !slices.ContainsFunc(c.Links, func(l link) bool { return i.on(l.Network).IPAddress != l.ip() })
}

// standIn makes sure that a stand-in is there, once the original does not run any more.
func (c *container) standIn(ctx context.Context, say func(string, ...any)) error {
	if len(c.Links) == 0 {
		return nil
	}
	if i, err := inspect(ctx, c.standInName()); err == nil && i.State.Running && c.sameAddresses(i) {
		return nil
	} else if err != nil && !errors.Is(err, errNotThere) {
		return err
	}
	if err := discard(ctx, c.standInName()); err != nil {
		return err
	}
	image, err := makeImage(ctx)
	if err != nil {
		return fmt.Errorf("the image of its stand-in: %w", err)
	}
	for _, l := range c.Links {
		again, err := c.takeAddress(ctx, l, say)
		defer again() // whoever had it comes back after the stand-in has it
		if err != nil {
			return err
		}
	}
	err = c.takePlace(ctx, image, c.Opened)
	if err != nil && len(c.Opened) > 0 {
		say("%s: its ports stay closed: %v", c.Name, err)
		err = c.takePlace(ctx, image, nil)
	}
	if err == nil {
		say("%s: in Docker the container %s keeps its address, names and ports from now on", c.Name, c.standInName())
	}
	return err
}

// takeAddress takes a container's address on one network from whoever got it from Docker meanwhile, and says how to connect
// that one again. It gets another address then, as it might with every restart.
func (c *container) takeAddress(ctx context.Context, l link, say func(string, ...any)) (again func(), err error) {
	again = func() {}
	var network struct {
		Containers map[string]struct{ IPv4Address string }
	}
	if err := engine(ctx, "GET", "/networks/"+l.Network, nil, &network); err != nil {
		return again, fmt.Errorf("its network %s: %w", l.Network, err)
	}
	for id, at := range network.Containers {
		if ip, _, _ := strings.Cut(at.IPv4Address, "/"); ip != l.ip() || id == c.ID {
			continue
		}
		i, err := inspect(ctx, id)
		if err != nil {
			return again, err
		}
		end, name := i.on(l.Network), strings.TrimPrefix(i.Name, "/")
		if end.IPAMConfig != nil && end.IPAMConfig.IPv4Address != "" {
			return again, fmt.Errorf("the container %s has its address %s, and asks for it by its own settings", name, l.ip())
		}
		if err := engine(ctx, "POST", "/networks/"+l.Network+"/disconnect", map[string]any{"Container": id}, nil); err != nil {
			return again, err
		}
		return func() {
			// Nothing may keep it off its network, not even the end of this program.
			err := engine(context.WithoutCancel(ctx), "POST", "/networks/"+l.Network+"/connect", map[string]any{"Container": id,
				"EndpointConfig": map[string]any{"Aliases": end.Aliases, "Links": end.Links, "DriverOpts": end.DriverOpts, "GwPriority": end.GwPriority}}, nil)
			if err != nil {
				say("%s is off its network. Run: docker network connect %s %s. %v", name, l.Network, name, err)
			} else {
				say("%s had got the address of %s from Docker, %s, and has another one now", name, c.Name, l.ip())
			}
		}, nil
	}
	return again, nil
}

// takePlace starts the stand-in where the original was.
func (c *container) takePlace(ctx context.Context, image string, ports map[string][]binding) error {
	for _, l := range c.Links {
		if l.Network != "bridge" {
			continue
		}
		// On Docker's own bridge nobody can ask for an address: each container gets the lowest that is free. So others hold
		// those that are lower, until the stand-in has the right one.
		for n := range 100 {
			name := fmt.Sprintf("%s-%d", c.standInName(), n)
			i, err := start(ctx, name, map[string]any{"Image": image, "HostConfig": map[string]any{"NetworkMode": l.Network}}, nil)
			defer discard(context.WithoutCancel(ctx), name)
			if err != nil {
				return err
			}
			if i.on(l.Network).IPAddress == l.ip() {
				if err := discard(ctx, name); err != nil {
					return err
				}
				break
			}
		}
	}
	exposed := map[string]struct{}{}
	for port := range ports {
		exposed[port] = struct{}{}
	}
	i, err := start(ctx, c.standInName(), map[string]any{
		"Image": image, "ExposedPorts": exposed,
		"HostConfig":       map[string]any{"NetworkMode": c.Links[0].Network, "PortBindings": ports, "Sysctls": map[string]string{"net.ipv4.conf.all.arp_ignore": "8"}},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{c.Links[0].Network: c.Links[0].place()}},
	}, c.Links[1:])
	if err == nil && !c.sameAddresses(i) {
		err = errors.New("its address cannot be had from Docker")
	}
	if err != nil {
		err = errors.Join(err, discard(context.WithoutCancel(ctx), c.standInName()))
	}
	return err
}

func start(ctx context.Context, name string, settings map[string]any, more []link) (*inspected, error) {
	var made struct{ ID string }
	if err := engine(ctx, "POST", "/containers/create?name="+url.QueryEscape(name), settings, &made); err != nil {
		return nil, err
	}
	for _, l := range more {
		if err := engine(ctx, "POST", "/networks/"+l.Network+"/connect", map[string]any{"Container": made.ID, "EndpointConfig": l.place()}, nil); err != nil {
			return nil, err
		}
	}
	if err := engine(ctx, "POST", "/containers/"+made.ID+"/start", nil, nil); err != nil {
		return nil, err
	}
	return inspect(ctx, made.ID)
}

// place is what a container has to ask for on this network to be found there as the original was.
func (l link) place() map[string]any {
	if l.Network == "bridge" { // which knows no names either
		return map[string]any{}
	}
	return map[string]any{"IPAMConfig": map[string]string{"IPv4Address": l.ip()}, "Aliases": l.Names}
}

func discard(ctx context.Context, name string) error {
	err := engine(ctx, "DELETE", "/containers/"+name+"?force=true", nil, nil)
	if errors.Is(err, errNotThere) {
		return nil
	}
	return err
}

// makeImage makes the stand-in's image, which holds this program and nothing else, unless it is there.
func makeImage(ctx context.Context) (string, error) {
	self, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(self)
	tag := hex.EncodeToString(sum[:6])
	name := standInImage + ":" + tag
	if err := engine(ctx, "GET", "/images/"+name+"/json", nil, nil); !errors.Is(err, errNotThere) {
		return name, err
	}
	var layer bytes.Buffer
	t := tar.NewWriter(&layer)
	t.WriteHeader(&tar.Header{Name: "transplant", Mode: 0o755, Size: int64(len(self)), Typeflag: tar.TypeReg, Format: tar.FormatPAX})
	t.Write(self)
	if err := t.Close(); err != nil {
		return "", err
	}
	q, err := http.NewRequestWithContext(ctx, "POST", "http://docker/images/create?fromSrc=-&repo="+standInImage+"&tag="+tag+"&changes="+url.QueryEscape(`ENTRYPOINT ["/transplant", "stand-in"]`), &layer)
	if err != nil {
		return "", err
	}
	r, err := docker.Do(q)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	if said, _ := io.ReadAll(r.Body); r.StatusCode >= 300 || bytes.Contains(said, []byte(`"error"`)) {
		return "", fmt.Errorf("the Docker engine: %s: %s", r.Status, said)
	}
	return name, nil
}

var errSecond = errors.New("another container runs in its place in Docker, with the files from before the move")

// second finds a container that was made anew in this one's place although it has moved, by docker compose for example.
func (c *container) second(ctx context.Context) string {
	var all []struct {
		ID     string `json:"Id"`
		Names  []string
		Labels map[string]string
	}
	if engine(ctx, "GET", "/containers/json", nil, &all) != nil {
		return ""
	}
	for _, o := range all {
		if o.ID != c.ID && (slices.Contains(o.Names, "/"+c.Name) || c.Service != "" && service(o.Labels) == c.Service) {
			return strings.TrimPrefix(strings.Join(o.Names, " "), "/")
		}
	}
	return ""
}

// service is what docker compose knows a container by, if it made it.
func service(labels map[string]string) string {
	const compose = "com.docker.compose."
	if labels[compose+"service"] == "" {
		return ""
	}
	return labels[compose+"project"] + "/" + labels[compose+"service"] + "/" + labels[compose+"container-number"]
}

// guardPlace is for a container that has moved: Docker keeps its place, and nobody else runs in it.
func (c *container) guardPlace(ctx context.Context, say func(string, ...any)) error {
	i, err := inspect(ctx, c.ID)
	if err != nil && !errors.Is(err, errNotThere) {
		return err
	}
	if i.State.Running {
		if i.State.Pid == c.PID && i.State.Paused {
			return nil
		} else if i.State.Pid == c.PID {
			err = pause(ctx, c.ID)
		} else { // somebody started it again. Its files are from before the move
			err = engine(ctx, "POST", "/containers/"+c.ID+"/stop?t=2", nil, nil)
		}
		if err != nil {
			return fmt.Errorf("the old copy runs again in Docker: %w", err)
		}
		say("%s: somebody let the old copy in Docker run again. It is stopped, because %s has moved. To be rid of it: transplant forget %s", c.Name, c.Name, c.Name)
		return nil
	}
	if name := c.second(ctx); name != "" {
		return fmt.Errorf("%w: %s", errSecond, name)
	}
	if wait := triedBefore[c.ID]; time.Now().Before(wait) {
		return nil
	}
	if err = c.standIn(ctx, say); err != nil { // it takes others off the network for a moment, so it is not tried all the time
		triedBefore[c.ID] = time.Now().Add(5 * time.Minute)
	}
	return err
}

var triedBefore = map[string]time.Time{}
