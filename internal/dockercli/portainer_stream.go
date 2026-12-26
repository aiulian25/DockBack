package dockercli

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func nativeClient(c *client.Client) bool { return c.DaemonHost() == portainerHost }

// Portainer Agent uses HTTP/2 upstream. Docker's Upgrade: tcp is rejected
// there, but exec/start also supports a normal multiplexed HTTP 200 body.
func execBody(ctx context.Context, c *client.Client, id string) (io.ReadCloser, error) {
	r, err := http.NewRequestWithContext(ctx, "POST", "http://portainer.invalid/v"+c.ClientVersion()+"/exec/"+id+"/start", strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	res, err := c.HTTPClient().Do(r)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, fmt.Errorf("Portainer exec returned HTTP %d", res.StatusCode)
	}
	return res.Body, nil
}

type execOutput struct {
	Reader io.Reader
	Close  func()
}

func attachExec(ctx context.Context, c *client.Client, id string) (execOutput, error) {
	if !nativeClient(c) {
		a, err := c.ContainerExecAttach(ctx, id, container.ExecStartOptions{})
		if err != nil {
			return execOutput{}, err
		}
		return execOutput{Reader: a.Reader, Close: a.Close}, nil
	}
	body, err := execBody(ctx, c, id)
	if err != nil {
		return execOutput{}, err
	}
	return execOutput{Reader: body, Close: func() { body.Close() }}, nil
}

// Run only DockBack's short-lived helpers under this wrapper. The real
// command runs via exec so binary output never passes through Docker logs.
// Mirror its success to PID 1 for callers that also check ContainerWait.
const waitForResult = `trap 'exit 0' USR1; trap 'exit 1' USR2; while :; do sleep 0.2; done`

func createStreamHelper(ctx context.Context, c *client.Client, cfg *container.Config, h *container.HostConfig, n *network.NetworkingConfig, p *ocispec.Platform, name string) (container.CreateResponse, error) {
	if nativeClient(c) {
		copy := *cfg
		copy.Cmd = append([]string{"sh", "-c", waitForResult, "dockback"}, cfg.Cmd...)
		copy.OpenStdin = false
		copy.StdinOnce = false
		copy.AttachStdin = false
		cfg = &copy
	}
	return c.ContainerCreate(ctx, cfg, h, n, p, name)
}

type helperStream struct {
	net.Conn
	in     *io.PipeWriter
	input  *io.PipeReader
	output net.Conn
	cancel context.CancelFunc
}

func (s *helperStream) Write(b []byte) (int, error) {
	if s.in == nil {
		return 0, io.ErrClosedPipe
	}
	return s.in.Write(b)
}

func (s *helperStream) CloseWrite() error {
	if s.in != nil {
		return s.in.Close()
	}
	return nil
}

func (s *helperStream) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.in != nil {
		s.in.CloseWithError(context.Canceled)
	}
	s.output.Close()
	return s.Conn.Close()
}
func attachStreamHelper(ctx context.Context, c *client.Client, id string, opts container.AttachOptions) (types.HijackedResponse, error) {
	if !nativeClient(c) {
		return c.ContainerAttach(ctx, id, opts)
	}
	a, b := net.Pipe()
	s := &helperStream{Conn: a, output: b}
	if opts.Stdin {
		s.input, s.in = io.Pipe()
	}
	return types.NewHijackedResponse(s, "application/vnd.docker.multiplexed-stream"), nil
}

func startStreamHelper(ctx context.Context, c *client.Client, id string, att types.HijackedResponse) error {
	s, ok := att.Conn.(*helperStream)
	if !ok {
		return c.ContainerStart(ctx, id, container.StartOptions{})
	}
	meta, err := c.ContainerInspect(ctx, id)
	if err != nil {
		return err
	}
	if meta.Config == nil || len(meta.Config.Cmd) < 5 || meta.Config.Cmd[2] != waitForResult {
		return errors.New("unexpected Portainer helper command")
	}
	if err = c.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return err
	}
	ctx, s.cancel = context.WithCancel(ctx)
	go func() {
		defer s.output.Close()
		if s.input != nil {
			defer s.input.Close()
			stop := context.AfterFunc(ctx, func() { s.input.CloseWithError(ctx.Err()) })
			defer stop()
		}
		cmd := meta.Config.Cmd[4:]
		var input io.Reader
		if s.input != nil {
			input = s.input
		}
		err := runNative(ctx, c, id, cmd, input, s.output)
		// Unblock an uploader even when the helper failed before copying stdin.
		if s.input != nil {
			s.input.CloseWithError(err)
		}
		finish, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		signal := "USR1"
		if err != nil {
			signal = "USR2"
		}
		if e := c.ContainerKill(finish, id, signal); e != nil {
			_ = c.ContainerKill(finish, id, "KILL")
			if err == nil {
				err = e
			}
		}
		if err != nil {
			_, _ = stdcopy.NewStdWriter(s.output, stdcopy.Systemerr).Write([]byte(err.Error()))
		}
	}()
	return nil
}

func runNative(ctx context.Context, c *client.Client, id string, cmd []string, input io.Reader, out io.Writer) (result error) {
	if input != nil {
		dir, err := stageInput(ctx, c, id, input)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, removeInput(c, id, dir)) }()
		// Pass the original argv verbatim. Neither commands nor paths are
		// interpolated into shell source. Verify that cat finished as well.
		cmd = append([]string{"sh", "-c", `d=$1; shift; (for f in "$d"/part-*; do cat "$f" || exit 1; done; touch "$d/complete") | "$@"; rc=$?; test -f "$d/complete" || exit 1; exit "$rc"`, "dockback", dir}, cmd...)
	}
	e, err := c.ContainerExecCreate(ctx, id, container.ExecOptions{Cmd: cmd, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return err
	}
	body, err := execBody(ctx, c, e.ID)
	if err != nil {
		return err
	}
	defer body.Close()
	if _, err = io.Copy(out, body); err != nil {
		return err
	}
	st, err := c.ContainerExecInspect(ctx, e.ID)
	if err != nil {
		return err
	}
	if st.Running || st.ExitCode != 0 {
		return fmt.Errorf("Portainer exec did not complete successfully (exit %d)", st.ExitCode)
	}
	return nil
}

func nativeImport(ctx context.Context, c *client.Client, id string, cmd []string, input io.Reader) (string, error) {
	r, w := io.Pipe()
	go func() { w.CloseWithError(runNative(ctx, c, id, cmd, input, w)) }()
	defer r.Close()
	out := &tailWriter{limit: maxExecOutputTail}
	_, err := stdcopy.StdCopy(out, out, r)
	return out.String(), err
}

var privateStage = regexp.MustCompile(`^/tmp/dockback-[0-9A-Za-z]+$`)

func removeInput(c *client.Client, id, dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := ExecCapture(ctx, c, id, []string{"rm", "-rf", "--", dir})
	if err != nil {
		return fmt.Errorf("could not clean up restore input at %s: %w", dir, err)
	}
	return nil
}

// Docker's archive endpoint accepts an ordinary HTTP upload. Stage a restore
// only in a private, randomly named directory in the receiving container.
// Split unknown-length streams into tar entries to bound DockBack memory.
func stageInput(ctx context.Context, c *client.Client, id string, r io.Reader) (string, error) {
	b, err := ExecCapture(ctx, c, id, []string{"mktemp", "-d", "/tmp/dockback-XXXXXXXXXXXX"})
	if err != nil {
		return "", fmt.Errorf("restore requires writable temporary space and mktemp: %w", err)
	}
	dir := strings.TrimSpace(string(b))
	if !privateStage.MatchString(dir) {
		return "", errors.New("unexpected restore staging directory")
	}
	// Docker holds the container lock while extracting an archive. Never
	// open the upload while waiting for input: a restore's symlink guard
	// may need to exec in this same helper before producing the next byte.
	err = stageParts(ctx, r, func(part io.Reader) error {
		return c.CopyToContainer(ctx, id, dir, part, container.CopyToContainerOptions{})
	})
	if err != nil {
		return "", errors.Join(fmt.Errorf("stage restore data: %w", err), removeInput(c, id, dir))
	}
	return dir, nil
}

// Each upload is a complete archive, independent of the upstream reader.
// Ordering by the fixed-width part name reconstructs the original stream.
func stageParts(ctx context.Context, r io.Reader, send func(io.Reader) error) error {
	buf := make([]byte, 4<<20)
	var part bytes.Buffer
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(r, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n == 0 && i > 0 {
			return nil
		}
		part.Reset()
		tw := tar.NewWriter(&part)
		if e := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("part-%012d", i), Size: int64(n), Mode: 0644}); e != nil {
			return e
		}
		if _, e := tw.Write(buf[:n]); e != nil {
			return e
		}
		if e := tw.Close(); e != nil {
			return e
		}
		if e := send(bytes.NewReader(part.Bytes())); e != nil {
			return e
		}
		if err != nil {
			return nil
		}
	}
}
