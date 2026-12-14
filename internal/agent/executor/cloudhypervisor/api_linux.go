//go:build virtrigaud_dev && linux

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cloudhypervisor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/redact"
)

// APISocketName is the file name of a VMM's API socket in its socket
// directory.
const APISocketName = "api.sock"

// The client's bounds.
const (
	// DefaultRequestTimeout bounds one API call other than vm.create and
	// vm.boot.
	DefaultRequestTimeout = 5 * time.Second
	// DefaultBootTimeout bounds vm.create and vm.boot.
	DefaultBootTimeout = 30 * time.Second
	// MaxResponseBytes bounds a response body; a larger one is refused.
	MaxResponseBytes = 256 << 10
	// maxErrorText bounds the text of an error body kept in an error.
	maxErrorText = 256
	// redactWindow bounds the start of an error body that is redacted
	// before it is cut to maxErrorText (redact.Bound's window), so that a
	// secret that starts within the bound is seen whole.
	redactWindow = redact.WindowFactor * maxErrorText
	// maxSocketPath is the longest path a unix socket address holds
	// (sun_path is 108 bytes with its terminating NUL).
	maxSocketPath = 107
	// maxHeaderBytes bounds the response headers.
	maxHeaderBytes = 16 << 10
)

// The VM states vm.info reports.
const (
	// StateCreated: vm.create done, not booted.
	StateCreated = "Created"
	// StateRunning: booted and running.
	StateRunning = "Running"
	// StateShutdown: shut down, the VMM still running.
	StateShutdown = "Shutdown"
	// StatePaused: booted and paused.
	StatePaused = "Paused"
)

// Serial and console modes.
const (
	// ModeTty writes to the VMM's standard output.
	ModeTty = "Tty"
	// ModeOff disables the device.
	ModeOff = "Off"
)

// ImageTypeRaw is the image type of a raw disk.
const ImageTypeRaw = "Raw"

var (
	// ErrSocketPath refuses a socket path that is not a clean absolute
	// path fitting a unix socket address.
	ErrSocketPath = errors.New("cloudhypervisor: invalid API socket path")
	// ErrResponseTooLarge refuses a response above MaxResponseBytes.
	ErrResponseTooLarge = errors.New("cloudhypervisor: API response too large")
	// ErrNotCreated is vm.info's answer for a VMM without a VM (404).
	ErrNotCreated = errors.New("cloudhypervisor: the VM is not created")
)

// StatusError is an API answer other than success.
type StatusError struct {
	// Call is the API call (for example "vm.boot").
	Call string
	// Code is the HTTP status code.
	Code int
	// Text is the start of the answer's body, printable ASCII only.
	Text string
}

// Error implements error.
func (e *StatusError) Error() string {
	return fmt.Sprintf("cloudhypervisor: %s answered %d: %s", e.Call, e.Code, e.Text)
}

// CPUsConfig is the VmConfig's cpus.
type CPUsConfig struct {
	// BootVCPUs and MaxVCPUs are equal: no hot-plug.
	BootVCPUs uint32 `json:"boot_vcpus"`
	MaxVCPUs  uint32 `json:"max_vcpus"`
}

// MemoryConfig is the VmConfig's memory.
type MemoryConfig struct {
	// Size is the memory size in bytes.
	Size uint64 `json:"size"`
}

// PayloadConfig is the VmConfig's payload.
type PayloadConfig struct {
	// Firmware is the firmware file.
	Firmware string `json:"firmware,omitempty"`
}

// DiskConfig is one VmConfig disk.
type DiskConfig struct {
	// Path is the disk file.
	Path string `json:"path"`
	// ReadOnly opens the disk read-only.
	ReadOnly bool `json:"readonly"`
	// ImageType is ImageTypeRaw: never probed from the file's content.
	ImageType string `json:"image_type,omitempty"`
	// ID names the disk.
	ID string `json:"id,omitempty"`
}

// ConsoleConfig is the VmConfig's serial or console.
type ConsoleConfig struct {
	// Mode is ModeTty or ModeOff.
	Mode string `json:"mode"`
}

// NetConfig is one virtio-net device: the part of cloud-hypervisor's
// NetConfig the agent sets (vm.add-net) and reads back (vm.info). The TAP
// queue travels as a descriptor with vm.add-net (SCM_RIGHTS), never in the
// body: no tap name, no host MAC, no MTU, no IP, so the VMM changes nothing
// on the host interface.
type NetConfig struct {
	// ID names the device (the agent's NIC name).
	ID string `json:"id"`
	// MAC is the guest MAC.
	MAC string `json:"mac"`
	// NumQueues is twice the queue pairs: 2 for the one queue of a TAP.
	NumQueues int `json:"num_queues"`
	// QueueSize is each queue's size.
	QueueSize int `json:"queue_size"`
}

// The virtio-net device's shape: one queue pair of the default size.
const (
	// NetNumQueues is NetConfig.NumQueues for one TAP queue.
	NetNumQueues = 2
	// NetQueueSize is NetConfig.QueueSize.
	NetQueueSize = 256
)

// VMConfig is the part of cloud-hypervisor's VmConfig the agent sets. Every
// field not named here keeps cloud-hypervisor's default. Net is never sent
// with vm.create: a vm.create body naming a network descriptor is refused
// (Cloud Hypervisor v55.0 answers 400, MissingFds; older releases dropped
// the descriptors). Each NIC is added before vm.boot with vm.add-net, and
// Net is read back from vm.info.
type VMConfig struct {
	CPUs    CPUsConfig    `json:"cpus"`
	Memory  MemoryConfig  `json:"memory"`
	Payload PayloadConfig `json:"payload"`
	Disks   []DiskConfig  `json:"disks"`
	Net     []NetConfig   `json:"net,omitempty"`
	Serial  ConsoleConfig `json:"serial"`
	Console ConsoleConfig `json:"console"`
}

// VMInfo is the part of vm.info the agent reads.
type VMInfo struct {
	// State is StateCreated, StateRunning, StateShutdown or StatePaused.
	State string `json:"state"`
	// Config is the configuration the VMM holds.
	Config VMConfig `json:"config"`
}

// Ping is the part of vmm.ping the agent reads.
type Ping struct {
	// Version is the VMM's version.
	Version string `json:"version"`
	// PID is the VMM's process id.
	PID int64 `json:"pid"`
}

// Client is a cloud-hypervisor API client over one VMM's unix socket. It
// never follows a redirect, uses no proxy, keeps no connection, and bounds
// every call by a timeout and every response by MaxResponseBytes.
type Client struct {
	hc             *http.Client
	dial           func(ctx context.Context) (net.Conn, error)
	requestTimeout time.Duration
	bootTimeout    time.Duration
}

// ClientOptions bound a client; zero values are the defaults.
type ClientOptions struct {
	RequestTimeout time.Duration
	BootTimeout    time.Duration
	// Peer is the identity every connection's peer credentials
	// (SO_PEERCRED) must carry; a client without one is refused. For a
	// unix stream socket they are those of the process that called
	// listen(): the executor binds and listens on each VMM's socket
	// itself and passes the listening descriptor to the VMM, so the peer
	// it expects is the agent's uid. The pid is never compared: it is the
	// agent process that listened, which an agent restart replaces while
	// the VMM keeps serving the socket. A socket listened on under any
	// other uid (a VMM's, which is never the agent's), put at the path, is
	// refused.
	Peer *Peer
}

// Peer is the expected peer credentials of an API connection.
type Peer struct {
	// UID is the uid of the process that listened on the socket.
	UID uint32
}

// ErrPeer refuses a connection whose peer is not the expected one, or a
// client without an expected peer.
var ErrPeer = errors.New("cloudhypervisor: the API socket's peer is not the expected one")

// checkPeer refuses c unless its peer credentials are want's.
func checkPeer(c net.Conn, want *Peer) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return ErrPeer
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPeer, err)
	}
	var cred *unix.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return fmt.Errorf("%w: %w", ErrPeer, err)
	}
	if serr != nil {
		return fmt.Errorf("%w: %w", ErrPeer, serr)
	}
	if cred.Uid != want.UID && !guard.Off(guard.CHAPIPeerChecked) {
		return fmt.Errorf("%w: uid %d", ErrPeer, cred.Uid)
	}
	return nil
}

// checkSocketPath refuses a path that is not clean and absolute or does not
// fit a unix socket address.
func checkSocketPath(path string) error {
	if guard.Off(guard.CHSocketPathChecked) {
		return nil
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || len(path) > maxSocketPath || strings.ContainsRune(path, 0) {
		return ErrSocketPath
	}
	return nil
}

// NewClient returns a client of the VMM whose API socket is socketPath.
func NewClient(socketPath string, o ClientOptions) (*Client, error) {
	if err := checkSocketPath(socketPath); err != nil {
		return nil, err
	}
	if o.Peer == nil {
		return nil, ErrPeer
	}
	if o.RequestTimeout <= 0 {
		o.RequestTimeout = DefaultRequestTimeout
	}
	if o.BootTimeout <= 0 {
		o.BootTimeout = DefaultBootTimeout
	}
	want := *o.Peer
	dial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, "unix", socketPath)
		if err != nil {
			return nil, err
		}
		if err := checkPeer(c, &want); err != nil {
			_ = c.Close()
			return nil, err
		}
		return c, nil
	}
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}
	return &Client{
		hc: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		dial:           dial,
		requestTimeout: o.RequestTimeout, bootTimeout: o.BootTimeout,
	}, nil
}

// Close releases the client's transport.
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// do runs one call: method on /api/v1/<call>, with in as its JSON body when
// set, decoding a 200 answer into out when set.
func (c *Client) do(ctx context.Context, method, call string, timeout time.Duration, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("cloudhypervisor: encode %s: %w", call, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost/api/v1/"+call, body)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: %s: %w", call, err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: %s: %w", call, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("cloudhypervisor: read %s: %w", call, err)
	}
	if len(data) > MaxResponseBytes && !guard.Off(guard.CHResponseBounded) {
		return fmt.Errorf("%w: %s", ErrResponseTooLarge, call)
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
	default:
		return &StatusError{Call: call, Code: resp.StatusCode, Text: printable(data)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("cloudhypervisor: decode %s: %w", call, err)
	}
	return nil
}

// printable is the start of b with every secret internal/redact recognises
// replaced by redact.Marker and every byte outside printable ASCII replaced,
// so an error never carries control characters or a credential the VMM
// quoted back. The body is redacted and bounded to maxErrorText by
// redact.Bound: from a window of redact.WindowFactor times the bound, whose
// edge never keeps part of a token (so a large body costs a bounded scan and
// a credential cut at the window's edge is dropped, not kept in part), and
// the cut never falls inside a marker.
func printable(b []byte) string {
	if len(b) > redactWindow {
		// One byte more than the window, so that redact.Window sees
		// that the body goes on.
		b = b[:redactWindow+1]
	}
	out := []byte(redact.Bound(string(b), maxErrorText, ""))
	for i, c := range out {
		if c < 0x20 || c > 0x7e {
			out[i] = '?'
		}
	}
	return string(out)
}

// Ping calls vmm.ping.
func (c *Client) Ping(ctx context.Context) (Ping, error) {
	var p Ping
	err := c.do(ctx, http.MethodGet, "vmm.ping", c.requestTimeout, nil, &p)
	return p, err
}

// Create calls vm.create with cfg.
func (c *Client) Create(ctx context.Context, cfg VMConfig) error {
	return c.do(ctx, http.MethodPut, "vm.create", c.bootTimeout, cfg, nil)
}

// Boot calls vm.boot.
func (c *Client) Boot(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.boot", c.bootTimeout, nil, nil)
}

// Shutdown calls vm.shutdown.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.shutdown", c.requestTimeout, nil, nil)
}

// PowerButton calls vm.power-button.
func (c *Client) PowerButton(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.power-button", c.requestTimeout, nil, nil)
}

// Reboot calls vm.reboot.
func (c *Client) Reboot(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.reboot", c.requestTimeout, nil, nil)
}

// ShutdownVMM calls vmm.shutdown: the VMM shuts its VM down and exits. The
// call is idempotent (Cloud Hypervisor v55.0), and the VMM may exit, with
// status 1 when a vCPU stop or thread join fails, before it answers: the
// caller decides from the VMM's presence, never from this answer.
func (c *Client) ShutdownVMM(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vmm.shutdown", c.requestTimeout, nil, nil)
}

// AddNet calls vm.add-net with cfg and passes files (the device's TAP
// queues) with the request by SCM_RIGHTS, the only way cloud-hypervisor
// takes a network descriptor (vm.add-net replaces any descriptor a JSON
// body names with the passed ones; cfg names none). It runs on its own connection to the same socket, with the same
// peer check and bounds as every other call. The caller keeps and closes
// files: the VMM holds its own copies once the call answered.
func (c *Client) AddNet(ctx context.Context, cfg NetConfig, files []*os.File) error {
	const call = "vm.add-net"
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	body, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: encode %s: %w", call, err)
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: %s: %w", call, err)
	}
	defer func() { _ = conn.Close() }()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("cloudhypervisor: %s: not a unix connection", call)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = uc.SetDeadline(dl)
	}
	req := []byte("PUT /api/v1/" + call + " HTTP/1.1\r\nHost: localhost\r\nAccept: application/json\r\n" +
		"Content-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\nConnection: close\r\n\r\n")
	req = append(req, body...)
	fds := make([]int, 0, len(files))
	for _, f := range files {
		// Without (*os.File).Fd, which would change the shared open file
		// description's blocking mode under the VMM.
		raw, err := f.SyscallConn()
		if err != nil {
			return fmt.Errorf("cloudhypervisor: %s: %w", call, err)
		}
		if err := raw.Control(func(fd uintptr) { fds = append(fds, int(fd)) }); err != nil { // #nosec G115 -- a descriptor
			return fmt.Errorf("cloudhypervisor: %s: %w", call, err)
		}
	}
	// The whole request and its descriptors go in one message: the VMM
	// attaches the descriptors received with a request to that request.
	n, oobn, err := uc.WriteMsgUnix(req, unix.UnixRights(fds...), nil)
	if err == nil && (n != len(req) || (len(fds) > 0 && oobn == 0)) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("cloudhypervisor: %s: send: %w", call, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(uc, maxHeaderBytes+MaxResponseBytes+1)), nil)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: %s: read: %w", call, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("cloudhypervisor: read %s: %w", call, err)
	}
	if len(data) > MaxResponseBytes && !guard.Off(guard.CHResponseBounded) {
		return fmt.Errorf("%w: %s", ErrResponseTooLarge, call)
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return nil
	}
	return &StatusError{Call: call, Code: resp.StatusCode, Text: printable(data)}
}

// Info calls vm.info. A VMM without a VM answers ErrNotCreated.
func (c *Client) Info(ctx context.Context) (VMInfo, error) {
	var info VMInfo
	err := c.do(ctx, http.MethodGet, "vm.info", c.requestTimeout, nil, &info)
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return VMInfo{}, ErrNotCreated
	}
	if err != nil {
		return VMInfo{}, err
	}
	switch info.State {
	case StateCreated, StateRunning, StateShutdown, StatePaused:
		return info, nil
	}
	return VMInfo{}, fmt.Errorf("cloudhypervisor: vm.info reports an unknown state %q", printable([]byte(info.State)))
}
