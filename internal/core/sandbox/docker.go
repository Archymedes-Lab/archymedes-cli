package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Runner runs `docker` with argv and returns how it ended. It is never a shell: argv reaches
// docker as given. A run that outlives timeout is killed and reported as exit code 124; an error
// means docker itself could not be started.
type Runner func(ctx context.Context, argv []string, timeout time.Duration) (Result, error)

// DockerOptions is how a Docker sandbox is made.
type DockerOptions struct {
	// Image is the image every sandbox starts from. Required.
	Image string
	// AllowInternet gives the container bridge networking; without it the network is "none".
	AllowInternet bool
	// Memory is docker's --memory value, "1g" when empty.
	Memory string
	// CPUs is docker's --cpus value, "1" when empty.
	CPUs string
	// Runner replaces the local docker program, for tests. Nil runs `docker`.
	Runner Runner
}

// Docker is a sandbox in a local container, driven through the docker program as argv-only
// subprocesses. It is the port of packages/core/src/providers/docker.ts.
type Docker struct {
	options DockerOptions
	// run is the runner with its output bound: omitted is how many bytes of output were left out.
	run func(ctx context.Context, argv []string, timeout time.Duration, limit int) (result Result, omitted int64, err error)
}

// NewDocker returns a Docker provider, or an error when no image is named.
func NewDocker(options DockerOptions) (*Docker, error) {
	if strings.TrimSpace(options.Image) == "" {
		return nil, errors.New("a Docker coding image is required")
	}
	d := &Docker{options: options, run: runDocker}
	if runner := options.Runner; runner != nil {
		d.run = func(ctx context.Context, argv []string, timeout time.Duration, limit int) (Result, int64, error) {
			result, err := runner(ctx, argv, timeout)
			if err != nil {
				return Result{}, 0, err
			}
			stdout, omitted := bound(result.Stdout, limit)
			stderr, _ := bound(result.Stderr, limit)
			return Result{ExitCode: result.ExitCode, Stdout: stdout, Stderr: stderr}, omitted, nil
		}
	}
	return d, nil
}

// runDocker is the real runner: the local docker program, with each output stream kept to limit.
func runDocker(ctx context.Context, argv []string, timeout time.Duration, limit int) (Result, int64, error) {
	timed, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout, stderr := newCapture(limit), newCapture(limit)
	command := exec.CommandContext(timed, "docker", argv...)
	command.Stdout, command.Stderr = stdout, stderr
	// The docker client can leave a child holding the pipes after it is killed; do not wait on it.
	command.WaitDelay = 2 * time.Second
	err := command.Run()
	result := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	var exit *exec.ExitError
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return Result{}, 0, ctx.Err()
	case timed.Err() != nil:
		result.ExitCode = 124
	case errors.As(err, &exit):
		if result.ExitCode = exit.ExitCode(); result.ExitCode < 0 {
			result.ExitCode = 124 // ended by a signal
		}
	default:
		return Result{}, 0, err
	}
	return result, stdout.Omitted(), nil
}

// Kind is "docker".
func (d *Docker) Kind() string { return "docker" }

// containerID is docker's own grammar for a container name or id. Holding ids to it keeps one
// from being read by docker as an option.
var containerID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func checkContainer(id string) error {
	if !containerID.MatchString(id) {
		return fmt.Errorf("not a Docker sandbox id: %q", id)
	}
	return nil
}

// containerName is "circuit-archymedes-<task>-<8 hex digits>", with the task cut to what docker
// accepts in a name.
func containerName(taskID string) (string, error) {
	units := utf16.Encode([]rune(taskID))
	if len(units) > 40 {
		units = units[:40]
	}
	safe := make([]byte, len(units))
	for i, u := range units {
		c := byte('_')
		if u < 128 && (u == '_' || u == '.' || u == '-' || u >= '0' && u <= '9' || u >= 'a' && u <= 'z' || u >= 'A' && u <= 'Z') {
			c = byte(u)
		}
		safe[i] = c
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	return "circuit-archymedes-" + string(safe) + "-" + hex.EncodeToString(suffix), nil
}

func output(result Result) string {
	if result.Stderr != "" {
		return result.Stderr
	}
	return result.Stdout
}

// Create starts a detached container that removes itself, with no network unless it is allowed,
// bounded memory and CPU, and a lifetime of the request's runtime plus thirty seconds.
func (d *Docker) Create(ctx context.Context, request Request) (string, error) {
	seconds, err := checkRuntime(request)
	if err != nil {
		return "", err
	}
	name, err := containerName(request.TaskID)
	if err != nil {
		return "", err
	}
	network, memory, cpus := "none", d.options.Memory, d.options.CPUs
	if d.options.AllowInternet {
		network = "bridge"
	}
	if memory == "" {
		memory = "1g"
	}
	if cpus == "" {
		cpus = "1"
	}
	result, _, err := d.run(ctx, []string{
		"run", "-d", "--rm",
		"--name", name,
		"--network", network,
		"--memory", memory,
		"--cpus", cpus,
		"--workdir", Root,
		"--label", "circuit-archymedes-task=" + request.TaskID,
		d.options.Image,
		"sleep", strconv.Itoa(seconds + 30),
	}, 30*time.Second, OutputLimit)
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		return "", fmt.Errorf("Docker sandbox creation failed: %s", strings.TrimSpace(output(result)))
	}
	return name, nil
}

// Run runs one program with `docker exec`, as argv.
func (d *Docker) Run(ctx context.Context, id string, command Command) (Result, error) {
	if err := ValidateCommand(command); err != nil {
		return Result{}, err
	}
	if err := checkContainer(id); err != nil {
		return Result{}, err
	}
	cwd := command.Cwd
	if cwd == "" {
		cwd = Root
	}
	argv := append([]string{"exec", "-w", cwd, id, command.Program}, command.Args...)
	result, _, err := d.run(ctx, argv, command.Timeout+5*time.Second, OutputLimit)
	return result, err
}

// WriteFile writes through a temporary file here and `docker cp`, after making the folder:
// docker cp does not create the folders above its target.
func (d *Docker) WriteFile(ctx context.Context, id, file string, content []byte) error {
	if err := ValidateFile(file, content); err != nil {
		return err
	}
	if err := checkContainer(id); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "circuit-archymedes-docker-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, content, 0o644); err != nil {
		return err
	}
	made, _, err := d.run(ctx, []string{"exec", id, "mkdir", "-p", path.Dir(file)}, 15*time.Second, OutputLimit)
	if err != nil {
		return err
	}
	if made.ExitCode != 0 {
		return fmt.Errorf("Docker workspace directory creation failed: %s", strings.TrimSpace(output(made)))
	}
	copied, _, err := d.run(ctx, []string{"cp", payload, id + ":" + file}, 30*time.Second, OutputLimit)
	if err != nil {
		return err
	}
	if copied.ExitCode != 0 {
		return fmt.Errorf("Docker file write failed: %s", strings.TrimSpace(output(copied)))
	}
	return nil
}

// ReadFile reads with `docker exec cat`.
func (d *Docker) ReadFile(ctx context.Context, id, file string) ([]byte, error) {
	if err := ValidateFile(file, nil); err != nil {
		return nil, err
	}
	if err := checkContainer(id); err != nil {
		return nil, err
	}
	// The capture keeps a little less than its limit, so ask for the read limit and a margin.
	result, omitted, err := d.run(ctx, []string{"exec", id, "cat", file}, 30*time.Second, ReadLimit+4*markerReserve)
	if err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("path '%s' does not exist", file)
	}
	if omitted > 0 || len(result.Stdout) > ReadLimit {
		return nil, fmt.Errorf("path '%s' is larger than the %d-byte read limit", file, ReadLimit)
	}
	return []byte(result.Stdout), nil
}

// Suspend does nothing: a container already survives between commands, and `docker pause` would
// only freeze its processes while still holding their memory.
func (d *Docker) Suspend(context.Context, string) error { return nil }

// Stop removes the container and everything in it. Like the TypeScript provider it does not
// report a container that is already gone.
func (d *Docker) Stop(ctx context.Context, id string) error {
	if err := checkContainer(id); err != nil {
		return err
	}
	_, _, err := d.run(ctx, []string{"rm", "-f", id}, 30*time.Second, OutputLimit)
	return err
}
