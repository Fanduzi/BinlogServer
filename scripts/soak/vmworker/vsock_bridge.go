//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	vsockDialTimeoutMs = 5000
	acceptPollMs       = 250
	vsockBacklog       = 64
)

// fdCloser adapts a raw listener fd to io.Closer for the registry.
type fdCloser struct{ fd int }

func (c fdCloser) Close() error { return unix.Close(c.fd) }

// dialLoopback connects to a guest-local 127.0.0.1 TCP port only, with a
// 5s dial timeout that is also cancellable via the registry context.
func dialLoopback(ctx context.Context, port int) (stream, error) {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp4",
		net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	return conn.(*net.TCPConn), nil
}

// vsockDial connects a nonblocking AF_VSOCK stream socket to the host
// (CID 2). Connect retries EINTR; completion is awaited with poll in
// slices of at most 250ms up to a 5s monotonic deadline, checking context
// cancellation between slices, and SO_ERROR is checked before use.
func vsockDial(ctx context.Context, port uint32) (stream, error) {
	fd, err := unix.Socket(unix.AF_VSOCK,
		unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fail := func(e error) (stream, error) {
		unix.Close(fd)
		return nil, e
	}
	sa := &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: port}
	deadline := time.Now().Add(vsockDialTimeoutMs * time.Millisecond)
	err = unix.Connect(fd, sa)
	for errors.Is(err, unix.EINTR) {
		err = unix.Connect(fd, sa)
	}
	if errors.Is(err, unix.EINPROGRESS) {
		err = waitVsockConnected(ctx, fd, deadline)
	}
	if err != nil {
		return fail(err)
	}
	return &fdStream{file: os.NewFile(uintptr(fd), "vsock-out")}, nil
}

func waitVsockConnected(ctx context.Context, fd int, deadline time.Time) error {
	for {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errors.New("vsock connect timeout")
		}
		slice := int(remaining / time.Millisecond)
		if slice > acceptPollMs {
			slice = acceptPollMs
		}
		if slice < 1 {
			slice = 1
		}
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}, slice)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		soerr, gerr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		if gerr != nil {
			return gerr
		}
		if soerr != 0 {
			return unix.Errno(soerr)
		}
		return nil
	}
}

// vsockListen binds a nonblocking AF_VSOCK stream socket on CID_ANY.
func vsockListen(port uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_VSOCK,
		unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return -1, err
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return -1, err
	}
	if err := unix.Listen(fd, vsockBacklog); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// vsockAcceptLoop accepts guest vsock connections (inbound) with a bounded
// poll wait and dials the configured guest loopback TCP target for each.
func (r *registry) vsockAcceptLoop(fd int, targetPort int) {
	defer r.wg.Done()
	for !r.isClosed() {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, acceptPollMs)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			if !r.isClosed() {
				fmt.Fprintf(os.Stderr, "vsock-bridge: poll: %v\n", err)
			}
			return
		}
		if n == 0 {
			continue
		}
		if fds[0].Revents&unix.POLLNVAL != 0 {
			return
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLERR|unix.POLLHUP) == 0 {
			continue
		}
		for {
			nfd, _, aerr := unix.Accept4(fd, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
			if errors.Is(aerr, unix.EAGAIN) || errors.Is(aerr, unix.EWOULDBLOCK) ||
				errors.Is(aerr, unix.EINTR) {
				break
			}
			if aerr != nil {
				if !r.isClosed() {
					fmt.Fprintf(os.Stderr, "vsock-bridge: accept: %v\n", aerr)
				}
				return
			}
			file := os.NewFile(uintptr(nfd), "vsock-in")
			r.wg.Add(1)
			go r.handleStream(&fdStream{file: file}, func() (stream, error) {
				return dialLoopback(r.ctx, targetPort)
			}, true)
		}
	}
}

// tcpAcceptLoop accepts guest loopback TCP connections (outbound) and
// dials the configured host vsock port for each.
func (r *registry) tcpAcceptLoop(ln *net.TCPListener, hostPort uint32) {
	defer r.wg.Done()
	for {
		conn, err := ln.AcceptTCP()
		if err != nil {
			if r.isClosed() {
				return
			}
			fmt.Fprintf(os.Stderr, "vsock-bridge: tcp accept: %v\n", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		r.wg.Add(1)
		go r.handleStream(conn, func() (stream, error) {
			return vsockDial(r.ctx, hostPort)
		}, false)
	}
}

func run(configPath string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	serial, err := os.ReadFile("/sys/block/vda/serial")
	if err != nil {
		return fmt.Errorf("read root serial: %w", err)
	}
	if strings.TrimSpace(string(serial)) != "soak-"+cfg.Run+"-r" {
		return fmt.Errorf("root serial is not soak-%s-r", cfg.Run)
	}
	reg := newRegistry(cfg.MaxConnections)

	// outbound: guest 127.0.0.1 TCP listen -> host vsock port
	for _, key := range sortedPortKeys(cfg.Outbound) {
		tcpPort, _ := portFromKey(key)
		ln, err := net.ListenTCP("tcp4",
			&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: tcpPort})
		if err != nil {
			reg.shutdownAll()
			return fmt.Errorf("tcp listen 127.0.0.1:%d: %w", tcpPort, err)
		}
		reg.addListener(ln)
		reg.wg.Add(1)
		go reg.tcpAcceptLoop(ln, uint32(cfg.Outbound[key]))
	}
	// inbound: guest vsock listen -> guest 127.0.0.1 TCP target
	for _, key := range sortedPortKeys(cfg.Inbound) {
		vsockPort, _ := portFromKey(key)
		fd, err := vsockListen(uint32(vsockPort))
		if err != nil {
			reg.shutdownAll()
			return fmt.Errorf("vsock listen %d: %w", vsockPort, err)
		}
		reg.addListener(fdCloser{fd})
		reg.wg.Add(1)
		go reg.vsockAcceptLoop(fd, cfg.Inbound[key])
	}

	watchSignals(reg.drainGracefully, reg.shutdownAll)
	fmt.Println("SOAK_VSOCK_BRIDGE_READY")
	reg.wait()
	return nil
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: vsock-bridge CONFIG_PATH")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintf(os.Stderr, "vsock-bridge: %v\n", err)
		os.Exit(1)
	}
}
