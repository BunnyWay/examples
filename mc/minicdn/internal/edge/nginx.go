package edge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// nginx is the nginx master process, run as a child of the agent with
// "daemon off" so the agent notices when it dies.
type nginx struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when the process has exited
	err  error         // exit status, valid after done is closed
}

func startNginx(confPath string) (*nginx, error) {
	cmd := exec.Command("nginx", "-c", confPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start nginx: %w", err)
	}
	n := &nginx{cmd: cmd, done: make(chan struct{})}
	go func() {
		n.err = cmd.Wait()
		close(n.done)
	}()
	return n, nil
}

func (n *nginx) running() bool {
	select {
	case <-n.done:
		return false
	default:
		return true
	}
}

// reload makes the master re-read its configuration (the "current" symlink)
// and gracefully replace its workers. SIGHUP returns at once, but the old
// workers keep accepting connections until the master has started the new
// ones, so reload waits for that: only then is the new configuration (and
// a purge-all that rides on it) really live.
func (n *nginx) reload(ctx context.Context) error {
	old := n.workers()
	if err := n.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		return err
	}
	if old == nil {
		return nil // no /proc to watch (not Linux)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		current := n.workers()
		replaced := len(current) > 0
		for pid := range current {
			if old[pid] {
				replaced = false
			}
		}
		if replaced {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("nginx did not start workers with the new configuration (see its error log)")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// workers returns the PIDs of the master's workers that accept new
// connections. A worker told to quit renames itself to "nginx: worker
// process is shutting down" and stops accepting, so it is not included.
// It returns nil when /proc is not available.
func (n *nginx) workers() map[int]bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	master := n.cmd.Process.Pid
	pids := make(map[int]bool)
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		// Fields after the parenthesised command name: state, then ppid.
		i := bytes.LastIndexByte(stat, ')')
		if i < 0 {
			continue
		}
		fields := strings.Fields(string(stat[i+1:]))
		if len(fields) < 2 || fields[1] != strconv.Itoa(master) {
			continue
		}
		cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if strings.TrimRight(string(cmdline), "\x00 ") == "nginx: worker process" {
			pids[pid] = true
		}
	}
	return pids
}

// stop asks nginx to finish in-flight requests and exit (SIGQUIT), and
// kills it if that takes longer than timeout.
func (n *nginx) stop(timeout time.Duration) {
	_ = n.cmd.Process.Signal(syscall.SIGQUIT)
	select {
	case <-n.done:
	case <-time.After(timeout):
		_ = n.cmd.Process.Kill()
		<-n.done
	}
}

// testNginxConfig runs "nginx -t" on confPath. On failure the error holds
// the first lines of nginx's output, which name the offending file and line.
func testNginxConfig(ctx context.Context, confPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nginx", "-t", "-q", "-c", confPath).CombinedOutput()
	if err == nil {
		return nil
	}
	// nginx prints each problem twice: once through error_log (with a
	// timestamp) and once prefixed with "nginx: ". Keep the latter.
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.HasPrefix(l, "nginx: ") && len(lines) < 3 {
			lines = append(lines, l)
		}
	}
	msg := strings.Join(lines, " | ")
	if msg == "" {
		msg, _, _ = strings.Cut(strings.TrimSpace(string(out)), "\n")
	}
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("nginx -t: %s", msg)
}

// nginxVersion returns e.g. "nginx/1.30.6", or "" if nginx is not runnable.
func nginxVersion() string {
	out, err := exec.Command("nginx", "-v").CombinedOutput()
	if err != nil {
		return ""
	}
	_, v, _ := bytes.Cut(bytes.TrimSpace(out), []byte("version: "))
	return string(v)
}
