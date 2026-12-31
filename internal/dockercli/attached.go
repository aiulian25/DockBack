package dockercli

import (
	"context"
	"io"

	"github.com/docker/docker/pkg/stdcopy"
)

// An attached stream is a hijacked connection, and a hijacked connection does not
// watch a context: closing it is the only thing that unblocks a read or a write
// on it. Every copy on such a stream that runs in the caller's own goroutine goes
// through one of these, so a deadline or a cancel ends it.

// closeOnCancel closes the stream when ctx ends. The returned release stops
// watching; call it once the copy is over.
func closeOnCancel(ctx context.Context, closeStream func()) (release func()) {
	stop := context.AfterFunc(ctx, closeStream)
	return func() { stop() }
}

// readAttached demultiplexes source until it ends or ctx does. The copy runs in
// the caller's goroutine, so when this returns nothing is still writing to stdout
// or stderr and what they hold can be read. When ctx ended first the error is
// ctx's, and whatever arrived before that is in the writers.
func readAttached(ctx context.Context, closeStream func(), source io.Reader, stdout, stderr io.Writer) error {
	release := closeOnCancel(ctx, closeStream)
	defer release()
	_, err := stdcopy.StdCopy(stdout, stderr, source)
	if cancelled := ctx.Err(); cancelled != nil {
		return cancelled
	}
	return err
}

// writeAttached copies source into the stream until source ends or ctx does. A
// write the other side is not reading blocks until the stream is closed.
func writeAttached(ctx context.Context, closeStream func(), stream io.Writer, source io.Reader) error {
	release := closeOnCancel(ctx, closeStream)
	defer release()
	_, err := io.Copy(stream, source)
	if cancelled := ctx.Err(); cancelled != nil {
		return cancelled
	}
	return err
}
