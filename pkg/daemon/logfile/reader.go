// Package logfile reads and follows the local user and root daemon log files.
package logfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/hpcloud/tail"
	"gopkg.in/tomb.v1"

	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

var tailFile = tail.TailFile

// Options controls which local daemon logs are read and which lines are emitted.
type Options struct {
	Follow       bool
	Lines        int32
	ConnectionID string
	Tun          string
	UserPath     string
	RootPath     string
}

type logSource struct {
	prefix      string
	path        string
	offset      int64
	openErr     error
	tail        *tail.Tail
	lines       <-chan *tail.Line
	terminalErr error
	reaped      bool
}

// Stream emits recent log lines and optionally follows new lines until ctx is cancelled.
// If only one log cannot be opened, Stream emits a warning and continues with the other.
func Stream(ctx context.Context, opts Options, send func(string) error) error {
	lines := int64(opts.Lines)
	if lines < 0 {
		lines = -lines
	}
	sources := []*logSource{
		{prefix: "[USER] ", path: opts.UserPath},
		{prefix: "[ROOT] ", path: opts.RootPath},
	}
	for _, source := range sources {
		source.offset, _, source.openErr = seekToLastLine(ctx, source.path, lines)
		if ctx.Err() != nil {
			return nil
		}
	}

	openSources(sources, opts.Follow)
	if activeSources(sources) == 0 {
		return joinOpenErrors(sources)
	}
	for _, source := range sources {
		if source.openErr == nil {
			continue
		}
		if err := send("warning: " + source.openErr.Error() + "\n"); err != nil {
			stopSources(sources)
			return errors.Join(err, joinTerminalErrors(sources))
		}
	}

	keep := makeLogFilter(opts.ConnectionID, opts.Tun)
	var streamErr error
	if opts.Follow {
		streamErr = streamFollow(ctx, sources, keep, send)
	} else {
		streamErr = streamRecent(ctx, sources, keep, send)
	}
	stopSources(sources)
	return errors.Join(streamErr, joinTerminalErrors(sources))
}

func openSources(sources []*logSource, follow bool) {
	for _, source := range sources {
		if source.openErr != nil {
			continue
		}
		source.tail, source.openErr = tailFile(source.path, newTailConfig(source.offset, follow))
		if source.openErr != nil {
			source.openErr = errorWithPath(source.path, source.openErr)
			continue
		}
		source.lines = source.tail.Lines
	}
}

func errorWithPath(path string, err error) error {
	if strings.Contains(err.Error(), path) {
		return err
	}
	return fmt.Errorf("open %s: %w", path, err)
}

func activeSources(sources []*logSource) int {
	active := 0
	for _, source := range sources {
		if source.lines != nil {
			active++
		}
	}
	return active
}

func joinOpenErrors(sources []*logSource) error {
	errs := make([]error, 0, len(sources))
	for _, source := range sources {
		if source.openErr != nil {
			errs = append(errs, source.openErr)
		}
	}
	return errors.Join(errs...)
}

func joinTerminalErrors(sources []*logSource) error {
	errs := make([]error, 0, len(sources))
	for _, source := range sources {
		if source.terminalErr != nil {
			errs = append(errs, source.terminalErr)
		}
	}
	return errors.Join(errs...)
}

// stopSources kills every producer before draining any channel. hpcloud/tail sends on an
// unbuffered channel, so Stop alone can deadlock: draining until closure lets blocked sends finish.
func stopSources(sources []*logSource) {
	for _, source := range sources {
		if source.tail != nil && !source.reaped {
			source.tail.Kill(nil)
		}
	}
	for _, source := range sources {
		reapSource(source)
	}
}

func reapSource(source *logSource) {
	if source.reaped {
		return
	}
	source.reaped = true
	if source.tail == nil {
		return
	}
	source.tail.Kill(nil)
	for range source.tail.Lines {
	}
	source.lines = nil
	if err := source.tail.Wait(); isTerminalError(err) {
		source.terminalErr = errors.Join(source.terminalErr, err)
	}
}

func isTerminalError(err error) bool {
	return err != nil && !errors.Is(err, tomb.ErrDying) && !errors.Is(err, tail.ErrStop)
}

func streamRecent(ctx context.Context, sources []*logSource, keep func(string) bool, send func(string) error) error {
	for _, source := range sources {
		for source.lines != nil {
			select {
			case <-ctx.Done():
				return nil
			case line, ok := <-source.lines:
				closed, err := handleLine(source, line, ok, keep, send)
				if err != nil {
					return err
				}
				if closed {
					break
				}
			}
		}
	}
	return nil
}

func streamFollow(ctx context.Context, sources []*logSource, keep func(string) bool, send func(string) error) error {
	active := activeSources(sources)
	for active > 0 {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-sources[0].lines:
			closed, err := handleLine(sources[0], line, ok, keep, send)
			if err != nil {
				return err
			}
			if closed {
				active--
			}
		case line, ok := <-sources[1].lines:
			closed, err := handleLine(sources[1], line, ok, keep, send)
			if err != nil {
				return err
			}
			if closed {
				active--
			}
		}
	}
	return nil
}

func handleLine(source *logSource, line *tail.Line, ok bool, keep func(string) bool, send func(string) error) (bool, error) {
	if !ok {
		reapSource(source)
		return true, nil
	}
	if line.Err != nil {
		source.terminalErr = errors.Join(source.terminalErr, line.Err)
		reapSource(source)
		return true, nil
	}
	if !keep(line.Text) {
		return false, nil
	}
	if err := send(source.prefix + line.Text + "\n"); err != nil {
		return false, err
	}
	return false, nil
}

// makeLogFilter keeps untagged/shared lines and lines whose tags match. Connection and TUN
// filters are ANDed; only a tag carrying a different whole-token value causes a line to be dropped.
func makeLogFilter(id, tun string) func(string) bool {
	if id == "" && tun == "" {
		return func(string) bool { return true }
	}
	return func(text string) bool {
		if id != "" && strings.Contains(text, plog.FieldConnID+"=") && !hasField(text, plog.FieldConnID, id) {
			return false
		}
		if tun != "" && strings.Contains(text, plog.FieldTun+"=") && !hasField(text, plog.FieldTun, tun) {
			return false
		}
		return true
	}
}

// hasField reports whether text contains "key=val" as a whole token, followed by a field
// separator (space or "]") or the end of the line.
func hasField(text, key, val string) bool {
	needle := key + "=" + val
	for i := 0; i <= len(text); {
		j := strings.Index(text[i:], needle)
		if j < 0 {
			return false
		}
		end := i + j + len(needle)
		if end == len(text) || text[end] == ' ' || text[end] == ']' {
			return true
		}
		i = i + j + 1
	}
	return false
}

func newTailConfig(offset int64, follow bool) tail.Config {
	return tail.Config{
		Follow:    follow,
		ReOpen:    follow,
		MustExist: true,
		Logger:    log.New(io.Discard, "", log.LstdFlags),
		Location:  &tail.SeekInfo{Offset: offset, Whence: io.SeekStart},
	}
}

// tailBlockSize is the chunk size used when scanning a log file backwards for the last N lines.
const tailBlockSize = 4096

func seekToLastLine(ctx context.Context, filename string, lines int64) (int64, int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	file, err := os.Open(filename)
	if err != nil {
		return 0, 0, err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return 0, 0, err
	}
	size := stat.Size()
	bufSize := int64(tailBlockSize)
	lineCount := int64(0)
	remaining := size

	for remaining > 0 {
		if err = ctx.Err(); err != nil {
			return 0, 0, err
		}
		chunkSize := bufSize
		if remaining < bufSize {
			chunkSize = remaining
		}
		pos := remaining - chunkSize
		_, err = file.Seek(pos, io.SeekStart)
		if err != nil {
			return 0, 0, err
		}

		buf := make([]byte, chunkSize)
		_, err = file.Read(buf)
		if err != nil {
			return 0, 0, err
		}

		for i := len(buf) - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				lineCount++
				if lineCount > lines {
					targetPos := pos + int64(i) + 1
					return targetPos, size, nil
				}
			}
		}
		remaining -= chunkSize
	}
	// Fewer lines than requested: start from the beginning, but report the real
	// file size so the follower tails from the current end, not byte 0.
	return 0, size, nil
}
