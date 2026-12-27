package mover

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// Connections are opened without end while this host forgets the hardware address behind them. All of them wait, and none is
// told that there is no way.
func TestForget(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	ctx := context.Background()
	l := link{Net: wire.Net{Address: "10.93.0.2/24", MAC: "02:00:00:00:00:09"}, Bridge: "forget"}
	if _, err := run.In(ctx, "link add forget type veth peer name forgotten\naddr add 10.93.0.1/24 dev forget\nlink set forget up\nlink set forgotten up\n", "ip", "-batch", "-"); err != nil {
		t.Fatal(err)
	}
	defer run.Out(ctx, "ip", "link", "del", "forget")
	var opened, turnedAway atomic.Int64
	over := make(chan struct{})
	ended := make(chan struct{}, 2)
	for range cap(ended) {
		go func() {
			defer func() { ended <- struct{}{} }()
			waiting := make([]int, 256)
			for i := range waiting {
				waiting[i] = -1
			}
			for i := 0; ; i = (i + 1) % len(waiting) {
				if fd := waiting[i]; fd >= 0 {
					if is, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR); err != nil || is != 0 {
						turnedAway.Add(1)
					}
					unix.Close(fd)
					waiting[i] = -1
				}
				select {
				case <-over:
					for _, fd := range waiting {
						if fd >= 0 {
							unix.Close(fd)
						}
					}
					return
				default:
				}
				fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
				if err != nil {
					continue
				}
				if err := unix.Connect(fd, &unix.SockaddrInet4{Port: 7000, Addr: [4]byte{10, 93, 0, 2}}); err != unix.EINPROGRESS {
					turnedAway.Add(1)
				}
				waiting[i] = fd
				opened.Add(1)
				time.Sleep(20 * time.Microsecond)
			}
		}()
	}
	for range 300 {
		if _, err := run.In(ctx, l.forget(), "ip", "-batch", "-"); err != nil {
			t.Error(err)
			break
		}
		time.Sleep(3 * time.Millisecond)
	}
	close(over)
	for range cap(ended) {
		<-ended
	}
	if opened.Load() < 3000 || turnedAway.Load() > 0 {
		t.Errorf("%d of %d connections were turned away", turnedAway.Load(), opened.Load())
	}
}
