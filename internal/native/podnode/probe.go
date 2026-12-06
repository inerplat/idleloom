package podnode

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/inerplat/idleloom/internal/procgroup"
)

// probeTarget is what a probe needs to know about the container it checks.
type probeTarget struct {
	container *corev1.Container
	podIP     string
	env       []string
	dir       string
	pathEnv   string
}

// runProbe performs one probe attempt and returns nil when it succeeds.
func runProbe(ctx context.Context, probe *corev1.Probe, target probeTarget) error {
	timeout := time.Duration(probe.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch {
	case probe.HTTPGet != nil:
		return probeHTTP(ctx, probe.HTTPGet, target)
	case probe.TCPSocket != nil:
		port, err := resolvePort(probe.TCPSocket.Port, target.container)
		if err != nil {
			return err
		}
		connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(probeHost(probe.TCPSocket.Host, target.podIP), strconv.Itoa(port)))
		if err != nil {
			return err
		}
		return connection.Close()
	case probe.Exec != nil:
		return probeExec(ctx, probe.Exec.Command, target)
	default:
		return fmt.Errorf("probe has no supported handler")
	}
}

func probeHTTP(ctx context.Context, action *corev1.HTTPGetAction, target probeTarget) error {
	port, err := resolvePort(action.Port, target.container)
	if err != nil {
		return err
	}
	scheme := strings.ToLower(string(action.Scheme))
	if scheme == "" {
		scheme = "http"
	}
	path := action.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+net.JoinHostPort(probeHost(action.Host, target.podIP), strconv.Itoa(port))+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "idleloom-probe")
	for _, header := range action.HTTPHeaders {
		if strings.EqualFold(header.Name, "Host") {
			request.Host = header.Value
			continue
		}
		request.Header.Add(header.Name, header.Value)
	}
	client := &http.Client{
		// A probe checks the endpoint it names. Like the kubelet, it does
		// not verify the serving certificate and does not chase redirects.
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 400 {
		return fmt.Errorf("HTTP probe returned status %d", response.StatusCode)
	}
	return nil
}

func probeExec(ctx context.Context, command []string, target probeTarget) error {
	if len(command) == 0 {
		return fmt.Errorf("exec probe has no command")
	}
	path, err := lookPath(command[0], target.pathEnv, target.dir)
	if err != nil {
		return err
	}
	probe := exec.Command(path, command[1:]...)
	probe.Env = target.env
	probe.Dir = target.dir
	procgroup.SetGroup(probe)
	if err := probe.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- probe.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = procgroup.Kill(probe.Process.Pid)
		<-done
		return fmt.Errorf("exec probe timed out")
	}
}

func probeHost(host, podIP string) string {
	if host != "" {
		return host
	}
	if podIP != "" {
		return podIP
	}
	return "127.0.0.1"
}

func resolvePort(port intstr.IntOrString, container *corev1.Container) (int, error) {
	if port.Type == intstr.Int {
		return port.IntValue(), nil
	}
	if number, err := strconv.Atoi(port.StrVal); err == nil {
		return number, nil
	}
	for _, candidate := range container.Ports {
		if candidate.Name == port.StrVal {
			return int(candidate.ContainerPort), nil
		}
	}
	return 0, fmt.Errorf("container has no port named %q", port.StrVal)
}

// probeSchedule holds a probe's timing with the Kubernetes defaults applied.
type probeSchedule struct {
	initialDelay     time.Duration
	period           time.Duration
	successThreshold int
	failureThreshold int
}

func scheduleFor(probe *corev1.Probe, unit time.Duration) probeSchedule {
	schedule := probeSchedule{
		initialDelay:     time.Duration(probe.InitialDelaySeconds) * unit,
		period:           time.Duration(probe.PeriodSeconds) * unit,
		successThreshold: int(probe.SuccessThreshold),
		failureThreshold: int(probe.FailureThreshold),
	}
	if schedule.period <= 0 {
		schedule.period = 10 * unit
	}
	if schedule.successThreshold <= 0 {
		schedule.successThreshold = 1
	}
	if schedule.failureThreshold <= 0 {
		schedule.failureThreshold = 3
	}
	return schedule
}
