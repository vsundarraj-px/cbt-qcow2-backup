// Package qemu wraps the qemu-img and qemu-nbd binaries.
//
// This package is the only place in the tree that knows anything about the
// qcow2 format, and it knows it only by delegation. Constitution principle II.
package qemu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Version returns the qemu-img version string, e.g. "8.2.2".
func Version(ctx context.Context) (string, error) {
	out, err := run(ctx, "qemu-img", "--version")
	if err != nil {
		return "", err
	}
	// "qemu-img version 8.2.2 (Debian ...)"
	fields := strings.Fields(out)
	for i, f := range fields {
		if f == "version" && i+1 < len(fields) {
			return fields[i+1], nil
		}
	}
	return strings.TrimSpace(out), nil
}

// Create makes an empty qcow2 image of the given virtual size, with no backing
// file. Chain parentage is recorded in the manifest and applied at restore time
// via Rebase -- see research.md R2.
func Create(ctx context.Context, path string, sizeBytes int64, clusterSize int) error {
	if sizeBytes <= 0 {
		return fmt.Errorf("qemu: refusing to create image of size %d", sizeBytes)
	}
	args := []string{"create", "-f", "qcow2"}
	if clusterSize > 0 {
		args = append(args, "-o", fmt.Sprintf("cluster_size=%d", clusterSize))
	}
	args = append(args, path, fmt.Sprintf("%d", sizeBytes))
	_, err := run(ctx, "qemu-img", args...)
	return err
}

// Check runs a consistency check on an image. It does not follow the backing chain.
func Check(ctx context.Context, path string) error {
	_, err := run(ctx, "qemu-img", "check", "-f", "qcow2", "--force-share", path)
	return err
}

// Rebase records parent as path's backing file without reading either image.
//
// "Unsafe" here means qemu does not reconcile data between the old and new
// backing files. That reconciliation is precisely what we must avoid: the delta
// in path was already computed against parent by the storage system, so any
// attempt by qemu to second-guess it would corrupt the result.
func Rebase(ctx context.Context, path, parent string) error {
	_, err := run(ctx, "qemu-img", "rebase", "-u",
		"-f", "qcow2", "-F", "qcow2", "-b", parent, path)
	return err
}

// Unlink clears any backing file reference, header-only.
func Unlink(ctx context.Context, path string) error {
	_, err := run(ctx, "qemu-img", "rebase", "-u", "-f", "qcow2", "-b", "", path)
	return err
}

// ConvertToDevice flattens the chain rooted at src onto an existing raw block
// device.
//
// zeroTarget adds -S 0, which writes zeros for ranges that are unallocated
// throughout the chain. Omitting it is only safe when the target is known to be
// already zeroed; on a reused device it leaves stale data visible in the gaps.
// ConvertToDevice flattens src onto device. onProgress, if non-nil, is called
// with the completion fraction (0..1) parsed live from qemu-img's `-p` output,
// so the caller can report it in the same format as the rest of the tool.
func ConvertToDevice(ctx context.Context, src, device string, zeroTarget bool, onProgress func(fraction float64)) error {
	args := []string{"convert", "-f", "qcow2", "-O", "raw", "-n", "-t", "none", "-W", "-p"}
	if zeroTarget {
		args = append(args, "-S", "0")
	}
	args = append(args, src, device)

	cmd := exec.CommandContext(ctx, "qemu-img", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if onProgress == nil {
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("qemu: qemu-img convert: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("qemu: convert stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("qemu: start qemu-img convert: %w", err)
	}
	done := make(chan struct{})
	go func() {
		scanConvertProgress(stdout, onProgress)
		close(done)
	}()
	waitErr := cmd.Wait()
	<-done
	if waitErr != nil {
		return fmt.Errorf("qemu: qemu-img convert: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// convertPctRe matches qemu-img's progress tokens, e.g. "(73.42/100%)".
var convertPctRe = regexp.MustCompile(`\(\s*([0-9.]+)\s*/\s*100%\)`)

// scanConvertProgress reads qemu-img's `-p` output (updated with carriage
// returns) and calls onProgress with each completion fraction.
func scanConvertProgress(r io.Reader, onProgress func(fraction float64)) {
	sc := bufio.NewScanner(r)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		for i, b := range data {
			if b == '\r' || b == '\n' {
				return i + 1, data[:i], nil
			}
		}
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	for sc.Scan() {
		if mm := convertPctRe.FindSubmatch(sc.Bytes()); mm != nil {
			if pct, err := strconv.ParseFloat(string(mm[1]), 64); err == nil {
				onProgress(pct / 100)
			}
		}
	}
}

// Info is the subset of `qemu-img info` we care about.
type Info struct {
	VirtualSize int64  `json:"virtual-size"`
	ActualSize  int64  `json:"actual-size"`
	Format      string `json:"format"`
	BackingFile string `json:"backing-filename"`
	ClusterSize int    `json:"cluster-size"`
}

func Stat(ctx context.Context, path string) (*Info, error) {
	out, err := run(ctx, "qemu-img", "info", "--output=json", "-f", "qcow2", "--force-share", path)
	if err != nil {
		return nil, err
	}
	var i Info
	if err := json.Unmarshal([]byte(out), &i); err != nil {
		return nil, fmt.Errorf("qemu: parse info for %s: %w", path, err)
	}
	return &i, nil
}

// NBDServer supervises a qemu-nbd child process exporting one qcow2 image over a
// unix socket.
//
// A unix socket rather than /dev/nbdX: the kernel client requires the nbd module
// on the host and a privileged pod, which Constitution principle V forbids.
type NBDServer struct {
	Image      string
	SocketPath string
	Export     string // empty selects the default export
	Stderr     *os.File

	cmd  *exec.Cmd
	done chan error
}

// Start launches qemu-nbd and blocks until the socket accepts connections or the
// process dies.
func (s *NBDServer) Start(ctx context.Context) error {
	if s.SocketPath == "" {
		return fmt.Errorf("qemu: NBDServer.SocketPath is required")
	}
	if err := os.MkdirAll(filepath.Dir(s.SocketPath), 0o700); err != nil {
		return fmt.Errorf("qemu: create socket dir: %w", err)
	}
	// A leftover socket from a crashed run makes qemu-nbd fail to bind.
	_ = os.Remove(s.SocketPath)

	args := []string{
		"--socket=" + s.SocketPath,
		"--format=qcow2",
		"--persistent",
		"--shared=4",
		"--cache=writeback",
		"--aio=threads",
		"--discard=unmap",
	}
	if s.Export != "" {
		args = append(args, "--export-name="+s.Export)
	}
	args = append(args, s.Image)

	cmd := exec.Command("qemu-nbd", args...)
	cmd.Stdout = os.Stderr
	if s.Stderr != nil {
		cmd.Stderr = s.Stderr
	} else {
		cmd.Stderr = os.Stderr
	}
	// Own process group so a stray signal to us does not orphan it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("qemu: start qemu-nbd: %w", err)
	}
	s.cmd = cmd
	s.done = make(chan error, 1)
	go func() { s.done <- cmd.Wait() }()

	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-s.done:
			// s.done is drained here and cmd.Wait will never send again, so
			// clear s.cmd -- otherwise a later Stop() blocks forever on it.
			s.cmd = nil
			_ = os.Remove(s.SocketPath)
			if err == nil {
				err = errors.New("exit status 0")
			}
			return fmt.Errorf("qemu: qemu-nbd exited during startup: %w", err)
		case <-ctx.Done():
			_ = s.Stop()
			return ctx.Err()
		default:
		}
		if fi, err := os.Stat(s.SocketPath); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return nil
		}
		if time.Now().After(deadline) {
			_ = s.Stop()
			return fmt.Errorf("qemu: qemu-nbd socket %s did not appear within 30s", s.SocketPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Stop terminates qemu-nbd, escalating to SIGKILL. Callers must disconnect their
// NBD client (which flushes) before calling this.
func (s *NBDServer) Stop() error {
	if s.cmd == nil || s.cmd.Process == nil {
		return nil
	}
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-s.done:
		s.cmd = nil
		_ = os.Remove(s.SocketPath)
		if err != nil && !isTerminated(err) {
			return fmt.Errorf("qemu: qemu-nbd exited badly: %w", err)
		}
		return nil
	case <-time.After(20 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.done
		s.cmd = nil
		_ = os.Remove(s.SocketPath)
		return fmt.Errorf("qemu: qemu-nbd did not exit on SIGTERM; killed")
	}
}

// isTerminated reports whether the process exited because of our own SIGTERM,
// which is a normal shutdown, not a failure.
func isTerminated(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
		return ws.Signaled() && ws.Signal() == syscall.SIGTERM
	}
	return false
}

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("qemu: %s %s: %w: %s",
			name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
