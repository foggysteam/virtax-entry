package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"transplant/internal/mover"
	"transplant/internal/run"
)

const unit = "transplant.service"

// watch looks after the containers that have moved. With --install, systemd starts it with this host.
func watch(args []string) error {
	stay := len(args) == 1 && args[0] == "--stay"
	if len(args) == 1 && args[0] == "--install" {
		return service("/etc/systemd/system", true)
	} else if len(args) > 0 && !stay {
		return errors.New("watch knows --install, or no flag at all")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return mover.Watch(ctx, stay, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "%s  %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	})
}

// watched makes sure that somebody waits next to a container that sleeps.
func watched() error {
	if mover.Watched() {
		return nil
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		return service("/run/systemd/system", false)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	log, err := os.OpenFile("/var/lib/transplant/watch.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(self, "watch")
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

// install copies this program to where only root can change it, since root is going to run it again and again.
func install() (string, error) {
	const home = "/usr/local/lib/transplant"
	self, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return "", err
	}
	// The one that is there may be running. It cannot be written then, but another one can take its name.
	path := filepath.Join(home, "transplant")
	if err := os.WriteFile(path+".new", self, 0o755); err != nil {
		return "", err
	}
	return path, os.Rename(path+".new", path)
}

// service lets systemd run transplant watch: until there is nothing left to watch, or for good.
func service(dir string, stay bool) error {
	self, err := install()
	if err != nil {
		return err
	}
	// What vx has to know may be secret, and systemd shows a unit to everybody.
	var known strings.Builder
	for _, v := range os.Environ() {
		if name, value, _ := strings.Cut(v, "="); strings.HasPrefix(name, "VIRTAX_") || name == "HOME" || name == "PATH" || strings.HasPrefix(name, "XDG_CONFIG") {
			fmt.Fprintf(&known, "%s=\"%s\"\n", name, strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", "$", `\$`).Replace(value))
		}
	}
	const environment = "/var/lib/transplant/environment"
	if err := os.MkdirAll(filepath.Dir(environment), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(environment, []byte(known.String()), 0o600); err != nil {
		return err
	}
	command, restart, start := self+" watch", "on-failure", []string{"start", unit}
	if stay {
		command, restart, start = command+" --stay", "always", []string{"enable", "--now", unit}
	}
	text := fmt.Sprintf(`[Unit]
Description=transplant: leads to containers that moved into virtax machines, and wakes those that sleep
After=docker.service virtax-worker.service network-online.target
Wants=network-online.target

[Service]
EnvironmentFile=%s
ExecStart=%s
Restart=%s
RestartSec=1
KillMode=mixed
OOMScoreAdjust=-900

[Install]
WantedBy=multi-user.target
`, environment, command, restart)
	if err := os.WriteFile(filepath.Join(dir, unit), []byte(text), 0o644); err != nil {
		return err
	}
	ctx := context.Background()
	if stay { // one that was to end by itself gives way
		run.Out(ctx, "systemctl", "stop", unit)
		os.Remove(filepath.Join("/run/systemd/system", unit))
	}
	if _, err := run.Out(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, err := run.Out(ctx, "systemctl", start...); err != nil {
		return err
	}
	for end := time.Now().Add(10 * time.Second); !mover.Watched(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			return fmt.Errorf("transplant watch did not start: journalctl -u %s says why", unit)
		}
	}
	return nil
}
