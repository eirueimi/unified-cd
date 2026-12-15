package runtime

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"

	"github.com/eirueimi/unified-cd/internal/imageref"
)

// appleContainer drives Apple's native `container` CLI on macOS. Its surface
// is docker-like; verify flags against the installed CLI and adjust runArgs
// if they diverge.
type appleContainer struct{}

func (a *appleContainer) Name() string { return "container" }

func (a *appleContainer) Available() bool {
	_, err := lookPath("container")
	return err == nil
}

func (a *appleContainer) runArgs(spec RunSpec) []string {
	args := []string{"run", "--rm"}
	args = append(args, spec.Image)
	shell := spec.Shell
	if len(shell) == 0 {
		shell = []string{"sh", "-c"}
	}
	args = append(args, shell...)
	args = append(args, spec.Script)
	return args
}

func (a *appleContainer) Pull(ctx context.Context, image string) error {
	if err := imageref.Validate(image); err != nil {
		return err
	}
	return runCapturingStderr(execCommand(ctx, "container", "pull", image))
}

func (a *appleContainer) Run(ctx context.Context, spec RunSpec, stdout, stderr io.Writer) (int, error) {
	if err := imageref.Validate(spec.Image); err != nil {
		return -1, err
	}
	prep, cleanup, eerr := prepareAppleEnv(spec.Env)
	defer cleanup()
	if eerr != nil {
		return -1, eerr
	}
	cmd := execCommand(ctx, "container", prep.withEnv(a.runArgs(spec))...)
	cmd.Env = prep.childEnv
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	return -1, err
}

// Create, Exec, CopyIn, CopyOut, and Remove mirror ociCLI's argv shape:
// Apple's `container` CLI is docker-compatible for run/exec/cp/rm (see
// runArgs/Pull/Run above, which already used the same grammar before this
// change).
// createArgs builds the argv for `run -d`; extracted from Create so tests can
// assert on the argv (notably -w for spec.WorkDir) without depending on
// exec.Cmd.Output()'s stdout plumbing. Mirrors ociCLI.createArgs, including
// spec.Entrypoint/spec.Args semantics (nil/empty = image's default
// entrypoint/CMD).
func (a *appleContainer) createArgs(spec CreateSpec) ([]string, error) {
	if err := imageref.Validate(spec.Image); err != nil {
		return nil, err
	}
	if spec.User != "" || len(spec.GroupAdd) > 0 || len(spec.CapDrop) > 0 || len(spec.CapAdd) > 0 ||
		spec.NoNewPrivileges || spec.ReadOnlyRootfs {
		return nil, fmt.Errorf("apple container: user, groups, capabilities, no-new-privileges and read-only rootfs are not supported (securityContext requires docker/podman/nerdctl)")
	}
	args := []string{"run", "-d"}
	if spec.CPULimit != "" {
		args = append(args, "--cpus", spec.CPULimit)
	}
	if spec.MemLimit != "" {
		args = append(args, "--memory", spec.MemLimit)
	}
	if spec.WorkDir != "" {
		args = append(args, "-w", spec.WorkDir)
	}
	for _, m := range spec.Mounts {
		// Deliberately kept on the `-v host:ctr[:ro]` form (unlike
		// ociCLI.createArgs, which switched to `--mount` for G6): this
		// driver only runs on macOS, where host paths have no drive-letter
		// colon, so `-v`'s colon-joined grammar is unambiguous. Apple's
		// `container` CLI's `--mount` support is also unverified, so
		// switching here would trade a real problem (Windows colon
		// ambiguity, which doesn't apply on macOS) for a speculative one.
		v := m.HostPath + ":" + m.ContainerPath
		if m.ReadOnly {
			v += ":ro"
		}
		args = append(args, "-v", v)
	}
	if len(spec.Entrypoint) > 0 && !noEmptyEntrypointClear["container"] {
		args = append(args, "--entrypoint", "")
	} else if len(spec.Entrypoint) > 0 {
		slog.Warn("runtime does not support clearing the image ENTRYPOINT (--entrypoint \"\"); "+
			"running command as positional args — the image's own ENTRYPOINT still applies", "runtime", "container")
	}
	args = append(args, spec.Image)
	args = append(args, spec.Entrypoint...)
	args = append(args, spec.Args...)
	return args, nil
}

func (a *appleContainer) Create(ctx context.Context, spec CreateSpec) (ContainerHandle, error) {
	if spec.NetworkContainer != "" {
		return ContainerHandle{}, fmt.Errorf("apple container: joining another container's network namespace is not supported (claim pod requires docker/podman/nerdctl)")
	}
	args, err := a.createArgs(spec)
	if err != nil {
		return ContainerHandle{}, err
	}
	prep, cleanup, err := prepareAppleEnv(spec.Env)
	defer cleanup()
	if err != nil {
		return ContainerHandle{}, err
	}
	createCmd := execCommand(ctx, "container", prep.withEnv(args)...)
	createCmd.Env = prep.childEnv
	out, err := createCmd.Output()
	if err != nil {
		return ContainerHandle{}, fmt.Errorf("container run -d: %w", err)
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return ContainerHandle{}, fmt.Errorf("container run -d: empty container id")
	}
	return ContainerHandle{ID: id}, nil
}

func (a *appleContainer) Exec(ctx context.Context, h ContainerHandle, spec ExecSpec, stdout, stderr io.Writer) (int, error) {
	args := []string{"exec"}
	shell := spec.Shell
	if len(shell) == 0 {
		shell = []string{"sh", "-c"}
	}
	args = append(args, h.ID)
	args = append(args, shell...)
	args = append(args, spec.Script)
	prep, cleanup, eerr := prepareAppleEnv(spec.Env)
	defer cleanup()
	if eerr != nil {
		return -1, eerr
	}
	cmd := execCommand(ctx, "container", prep.withEnv(args)...)
	cmd.Env = prep.childEnv
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	return -1, err
}

func (a *appleContainer) CopyIn(ctx context.Context, h ContainerHandle, hostPath, containerPath string) error {
	return execCommand(ctx, "container", "cp", hostPath, h.ID+":"+containerPath).Run()
}

func (a *appleContainer) CopyOut(ctx context.Context, h ContainerHandle, containerPath, hostPath string) error {
	return execCommand(ctx, "container", "cp", h.ID+":"+containerPath, hostPath).Run()
}

func (a *appleContainer) Remove(ctx context.Context, h ContainerHandle) error {
	return execCommand(ctx, "container", "rm", "-f", h.ID).Run()
}

func (a *appleContainer) Logs(ctx context.Context, h ContainerHandle, stdout, stderr io.Writer) error {
	cmd := execCommand(ctx, "container", "logs", "-f", h.ID)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err == nil || ctx.Err() != nil {
		return nil
	}
	if _, ok := err.(*exec.ExitError); ok {
		return nil
	}
	return fmt.Errorf("container logs -f: %w", err)
}

func (a *appleContainer) ExitCode(ctx context.Context, h ContainerHandle) (int, error) {
	out, err := execCommand(ctx, "container", "inspect", "-f", "{{.State.ExitCode}}", h.ID).Output()
	if err != nil {
		return 0, fmt.Errorf("container inspect exitcode: %w", err)
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}
