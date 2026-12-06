package podnode

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/inerplat/idleloom/internal/procgroup"
)

// exitUnknown is reported for a process whose exit status could not be
// collected, the same code the kubelet uses for a container it lost track of.
const exitUnknown = 137

type processSpec struct {
	path    string
	args    []string
	env     []string
	dir     string
	logPath string
}

type exitResult struct {
	code   int32
	signal int32
	at     time.Time
	// unknown is set when the process was adopted after an agent restart:
	// it is not this process's child, so its exit status is not available.
	unknown bool
}

// process is one container's process group leader.
type process struct {
	pid       int
	token     string
	startedAt time.Time
	exited    chan struct{}
	result    exitResult
}

// startProcess launches the command as the leader of its own process group
// with its output going straight to the log file. Writing to the file rather
// than through a pipe is what lets the process outlive an agent restart.
func startProcess(spec processSpec) (*process, error) {
	if err := os.MkdirAll(filepath.Dir(spec.logPath), 0o755); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(spec.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer func() { _ = log.Close() }()
	command := exec.Command(spec.path, spec.args...)
	command.Path = spec.path
	command.Env = spec.env
	command.Dir = spec.dir
	command.Stdout = log
	command.Stderr = log
	procgroup.SetGroup(command)
	if err := command.Start(); err != nil {
		return nil, err
	}
	started := &process{pid: command.Process.Pid, startedAt: time.Now(), exited: make(chan struct{})}
	started.token, _ = processStartToken(started.pid)
	go func() {
		err := command.Wait()
		started.result = exitResult{at: time.Now()}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			started.result.code = int32(exit.ExitCode())
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				started.result.signal = int32(status.Signal())
				started.result.code = 128 + started.result.signal
			}
		} else if err != nil {
			started.result.code = exitUnknown
			started.result.unknown = true
		}
		// The leader is gone; nothing it left behind in its group should
		// keep running, or holding the memory and ports the Pod was given.
		_ = procgroup.Kill(started.pid)
		close(started.exited)
	}()
	return started, nil
}

// adoptProcess watches a process started by an earlier run of the agent. It
// returns nil when that process is no longer the one that was recorded.
func adoptProcess(pid int, token string, startedAt time.Time, interval time.Duration) *process {
	if !sameProcess(pid, token) {
		return nil
	}
	adopted := &process{pid: pid, token: token, startedAt: startedAt, exited: make(chan struct{})}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			if sameProcess(pid, token) {
				continue
			}
			adopted.result = exitResult{code: exitUnknown, at: time.Now(), unknown: true}
			_ = procgroup.Kill(pid)
			close(adopted.exited)
			return
		}
	}()
	return adopted
}

func sameProcess(pid int, token string) bool {
	if pid <= 0 || token == "" {
		return false
	}
	alive, err := procgroup.Alive(pid)
	if err != nil || !alive {
		return false
	}
	current, err := processStartToken(pid)
	return err == nil && current == token
}

// stop asks the process group to exit and force-kills it after the grace
// period. It returns once the leader has exited.
func (p *process) stop(grace time.Duration) {
	select {
	case <-p.exited:
		return
	default:
	}
	_ = procgroup.Terminate(p.pid)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-p.exited:
		return
	case <-timer.C:
	}
	_ = procgroup.Kill(p.pid)
	<-p.exited
}

// processStartToken identifies one incarnation of a PID, so a recycled PID is
// never mistaken for the process that was recorded.
func processStartToken(pid int) (string, error) {
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return "", err
		}
		// The command name is parenthesised and may itself contain spaces
		// or parentheses, so fields are counted from the last ')'.
		text := string(data)
		end := strings.LastIndexByte(text, ')')
		fields := strings.Fields(text[end+1:])
		if end < 0 || len(fields) < 20 {
			return "", fmt.Errorf("unexpected /proc/%d/stat", pid)
		}
		if fields[0] == "Z" {
			return "", fmt.Errorf("process %d is a zombie", pid)
		}
		return strconv.Itoa(pid) + "@" + fields[19], nil
	}
	output, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "lstart=").Output()
	if err != nil {
		return "", fmt.Errorf("read process start time: %w", err)
	}
	value := strings.TrimSpace(string(output))
	if value == "" {
		return "", fmt.Errorf("process %d has no start time", pid)
	}
	return strconv.Itoa(pid) + "@" + value, nil
}

// lookPath finds an executable the way a shell would, but against the
// container's PATH and working directory rather than the agent's.
func lookPath(file, pathEnv, dir string) (string, error) {
	if strings.ContainsRune(file, filepath.Separator) {
		path := file
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if err := executable(path); err != nil {
			return "", fmt.Errorf("%s: %w", file, err)
		}
		return path, nil
	}
	for _, directory := range filepath.SplitList(pathEnv) {
		if directory == "" {
			continue
		}
		if !filepath.IsAbs(directory) {
			directory = filepath.Join(dir, directory)
		}
		path := filepath.Join(directory, file)
		if executable(path) == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("%q is not installed on this host (searched PATH %s)", file, pathEnv)
}

func executable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("is a directory")
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return fmt.Errorf("is not executable")
	}
	return nil
}
