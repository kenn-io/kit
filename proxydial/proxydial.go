// Package proxydial connects to a remote through an operator-configured
// stdio helper. Each new connection starts a fresh helper, so it can pick up
// rotated credentials without restarting the caller.
package proxydial

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
)

// Config belongs to one remote. Only load it from trusted local configuration:
// setting ProxyCommand grants permission to run a program as the current user.
// Callers own destination and redirect policy.
type Config struct {
	// ProxyCommand is an executable followed by arguments, not a shell
	// command. In arguments (never the executable), %h is the unbracketed
	// host (including any IPv6 zone), %p the numeric port and %% a literal
	// percent sign. The helper must carry only connection data on stdin/stdout
	// and exit with the connection. Keep credentials out of argv.
	ProxyCommand []string `toml:"proxy_command,omitempty" json:"proxy_command,omitempty"`
}

// Transport clones the default HTTP transport. With no command it retains
// normal environment proxy handling. Otherwise the helper is the sole proxy;
// it receives the destination, not the address of an HTTP proxy. TLS stays
// with the transport. Reuse the result for requests to the same remote.
func (c Config) Transport() (*http.Transport, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || base == nil {
		return nil, errors.New("proxydial: default transport is not an *http.Transport")
	}
	tr := base.Clone()
	if len(c.ProxyCommand) == 0 {
		return tr, nil
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	c.ProxyCommand = slices.Clone(c.ProxyCommand)
	tr.Proxy = nil
	tr.DialTLS = nil //nolint:staticcheck // Clear the legacy TLS hook too: net/http would use it instead of DialContext.
	tr.DialTLSContext = nil
	tr.DialContext = c.DialContext
	return tr, nil
}

func (c Config) validate() error {
	if strings.TrimSpace(c.ProxyCommand[0]) == "" || strings.ContainsAny(c.ProxyCommand[0], "%\x00") {
		return errors.New("proxydial: expected a literal executable name")
	}
	for _, arg := range c.ProxyCommand[1:] {
		if strings.ContainsRune(arg, 0) {
			return errors.New("proxydial: invalid command argument")
		}
	}
	return nil
}

// DialContext has the signature of net.Dialer.DialContext and pgx's DialFunc.
// With no command it uses a zero net.Dialer. Otherwise it accepts TCP host:port
// targets and returns once the helper starts, not when it reaches the remote.
// Set I/O deadlines for the handshake and close the connection when done.
// Canceling ctx after a successful dial does not tear down the connection.
// The helper's exit closes input while buffered stdout remains readable. A
// stalled inherited pipe can surface [exec.ErrWaitDelay] when reading.
//
// A failed helper exit surfaces on Read as an *exec.ExitError. Its Stderr
// holds at most the first 4 KiB of diagnostics, which may contain secrets
// and are intentionally absent from the error text.
func (c Config) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if len(c.ProxyCommand) == 0 {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, net.UnknownNetworkError(network)
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	// Never let an untrusted destination inject a helper option.
	if !validHost(host) {
		return nil, errors.New("proxydial: invalid destination host")
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return nil, errors.New("proxydial: invalid destination port")
	}
	replace := strings.NewReplacer("%%", "%", "%h", host, "%p", port)
	args := slices.Clone(c.ProxyCommand[1:])
	for i := range args {
		args[i] = replace.Replace(args[i])
	}
	// A transport can cancel its dial context as soon as it has the
	// connection. The returned connection owns the process after Start.
	cmd := consolewindow.CommandContext(context.WithoutCancel(ctx), c.ProxyCommand[0], args...)
	return start(ctx, cmd)
}

var hostname = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func validHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		// netip permits arbitrary zone text. Accept common interface names
		// and numeric zones, but never whitespace or an option-like prefix.
		return ip.Zone() == "" || hostname.MatchString(ip.Zone())
	}
	return hostname.MatchString(host)
}

// In-memory pipes supply portable deadlines and let the helper's input close
// without discarding any remaining output.
type conn struct {
	net.Conn // the read side
	input    net.Conn
	cmd      *exec.Cmd
	stdout   *os.File
	done     chan struct{}
	err      error // published by closing done
}

func start(ctx context.Context, cmd *exec.Cmd) (net.Conn, error) {
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("proxydial: open stdout: %w", err)
	}
	defer func() { _ = stdoutWriter.Close() }()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		return nil, fmt.Errorf("proxydial: open stdin: %w", err)
	}
	var diag diagnostic
	// Give the child a file directly, so WaitDelay cannot expire while an
	// os/exec output copier is blocked on an idle consumer. Keep its bound
	// for inherited stderr, which is copied into a nonblocking buffer.
	cmd.Stdout, cmd.Stderr = stdoutWriter, &diag
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		return nil, fmt.Errorf("proxydial: start: %w", err)
	}
	read, helperOutput := net.Pipe()
	write, helperInput := net.Pipe()
	c := &conn{Conn: read, input: write, cmd: cmd, stdout: stdout, done: make(chan struct{})}
	// Wait must not own the input copier: reading from the caller may block
	// after the process exits. Close the input on EOF or a failed copy.
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		_, _ = io.Copy(stdin, helperInput)
		_ = helperInput.Close()
		_ = stdin.Close()
	}()
	output := &stdoutReader{file: stdout, wait: cmd.WaitDelay}
	exited := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = cmd.Wait()
		_ = helperInput.Close()
		if exit, ok := errors.AsType[*exec.ExitError](exitErr); ok {
			exit.Stderr = diag
		}
		output.processExited()
		close(exited)
	}()
	go func() {
		defer close(c.done)
		_, readErr := io.Copy(helperOutput, output)
		_ = stdout.Close()
		if readErr != nil {
			_ = helperInput.Close()
		}
		<-exited
		c.err = exitErr
		if c.err == nil {
			c.err = readErr
		}
		_ = helperOutput.Close()
		<-sent
	}()
	if err := ctx.Err(); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// stdoutReader bounds only waits on the raw pipe after the helper exits. A
// consumer that pauses while data is in the pipe or in io.Copy's fixed-size
// buffer never uses up that wait. Only the stdout copier calls Read.
type stdoutReader struct {
	file *os.File
	wait time.Duration

	mu       sync.Mutex
	exited   bool
	reading  bool
	timer    *time.Timer
	timedOut bool
}

// startTimer is called with mu held for the current raw read. Close also
// interrupts reads on Windows anonymous pipes, which have no read deadlines.
func (r *stdoutReader) startTimer() {
	var timer *time.Timer
	timer = time.AfterFunc(r.wait, func() {
		r.mu.Lock()
		active := r.timer == timer
		if active {
			r.timedOut = true
		}
		r.mu.Unlock()
		if active {
			_ = r.file.Close()
		}
	})
	r.timer = timer
}

func (r *stdoutReader) processExited() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.exited = true
	if r.reading {
		r.startTimer()
	}
}

func (r *stdoutReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	r.reading = true
	if r.exited {
		r.startTimer()
	}
	r.mu.Unlock()

	n, err := r.file.Read(p)
	r.mu.Lock()
	r.reading = false
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	timedOut := r.timedOut
	r.mu.Unlock()
	if timedOut {
		return n, exec.ErrWaitDelay
	}
	return n, err
}

func (c *conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.EOF) {
		<-c.done
		if c.err != nil {
			return n, fmt.Errorf("proxydial: helper: %w", c.err)
		}
	}
	return n, err
}

func (c *conn) Write(p []byte) (int, error) {
	return c.input.Write(p)
}

func (c *conn) SetWriteDeadline(t time.Time) error {
	return c.input.SetWriteDeadline(t)
}

func (c *conn) SetDeadline(t time.Time) error {
	readErr := c.SetReadDeadline(t)
	if writeErr := c.SetWriteDeadline(t); writeErr != nil && !errors.Is(writeErr, io.ErrClosedPipe) {
		return errors.Join(readErr, writeErr)
	}
	// A closed input must not prevent setting the deadline for buffered
	// output that remains readable.
	return readErr
}

func (c *conn) Close() error {
	err := c.Conn.Close()
	_ = c.input.Close()
	_ = c.cmd.Process.Kill()
	_ = c.stdout.Close()
	<-c.done
	return err
}

type diagnostic []byte

func (d *diagnostic) Write(p []byte) (int, error) {
	*d = append(*d, p[:min(len(p), 4096-len(*d))]...)
	return len(p), nil
}
