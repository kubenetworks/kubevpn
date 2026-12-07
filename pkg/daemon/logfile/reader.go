// Package logfile reads and follows the local user and root daemon log files.
package logfile

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"runtime"
	"strings"

	"github.com/hpcloud/tail"
	"gopkg.in/tomb.v1"

	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

var (
	tailFile       = tail.TailFile
	followTailFile = openTailFile
)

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
	prefix        string
	path          string
	offset        int64
	file          *os.File
	info          os.FileInfo
	snapshotReady bool
	warned        bool
	openErr       error
	tail          *tail.Tail
	lines         <-chan *tail.Line
	terminalErr   error
	reaped        bool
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
	prepareInitialSources(ctx, sources, lines)
	defer closeInitialFiles(sources)
	if ctx.Err() != nil {
		return nil
	}
	if initialSourceCount(sources) == 0 {
		return joinOpenErrors(sources)
	}
	if err := warnUnavailableSources(sources, send); err != nil {
		return err
	}

	keep := makeLogFilter(opts.ConnectionID, opts.Tun)
	if err := readInitialSnapshots(ctx, sources, keep, send); err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil
		}
		return err
	}
	if ctx.Err() != nil || !opts.Follow {
		return nil
	}

	openSources(ctx, sources, lines)
	if activeSources(sources) == 0 {
		return joinOpenErrors(sources)
	}
	if err := warnUnavailableSources(sources, send); err != nil {
		stopSources(sources)
		return errors.Join(err, joinTerminalErrors(sources))
	}
	streamErr := streamFollow(ctx, sources, keep, send)
	stopSources(sources)
	return errors.Join(streamErr, joinTerminalErrors(sources))
}

func prepareInitialSources(ctx context.Context, sources []*logSource, lines int64) {
	for _, source := range sources {
		source.file, source.openErr = os.Open(source.path)
		if source.openErr != nil {
			continue
		}
		source.offset, _, source.openErr = seekToLastLine(ctx, source.file, lines)
		if source.openErr != nil {
			_ = source.file.Close()
			source.file = nil
			continue
		}
		_, source.openErr = source.file.Seek(source.offset, io.SeekStart)
		if source.openErr != nil {
			_ = source.file.Close()
			source.file = nil
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func initialSourceCount(sources []*logSource) int {
	count := 0
	for _, source := range sources {
		if source.file != nil {
			count++
		}
	}
	return count
}

func closeInitialFiles(sources []*logSource) {
	for _, source := range sources {
		if source.file != nil {
			_ = source.file.Close()
			source.file = nil
		}
	}
}

func readInitialSnapshots(ctx context.Context, sources []*logSource, keep func(string) bool, send func(string) error) error {
	for _, source := range sources {
		if source.file == nil {
			continue
		}
		if err := readInitialSnapshot(ctx, source, keep, send); err != nil {
			return err
		}
		_ = source.file.Close()
		source.file = nil
	}
	return nil
}

// readInitialSnapshot uses ordinary file reads so an unterminated final line is emitted at EOF.
// At EOF the buffered reader is empty, making the file's current position the exact consumed offset.
func readInitialSnapshot(ctx context.Context, source *logSource, keep func(string) bool, send func(string) error) error {
	reader := bufio.NewReader(source.file)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		text, readErr := reader.ReadString('\n')
		if len(text) > 0 {
			text = strings.TrimSuffix(text, "\n")
			if keep(text) {
				if err := send(source.prefix + text + "\n"); err != nil {
					return err
				}
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return readErr
			}
			break
		}
	}
	var err error
	source.offset, err = source.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	source.info, err = source.file.Stat()
	if err != nil {
		return err
	}
	source.snapshotReady = true
	return nil
}

func openSources(ctx context.Context, sources []*logSource, lines int64) {
	for _, source := range sources {
		if !source.snapshotReady || source.openErr != nil {
			continue
		}
		source.tail, source.openErr = followTailFile(ctx, source, lines)
		if source.openErr != nil {
			source.openErr = errorWithPath(source.path, source.openErr)
			continue
		}
		source.lines = source.tail.Lines
	}
}

// openTailFile verifies that the path still refers to the snapshot inode and has not shrunk.
// A replacement or truncation gets a newly computed recent offset instead of a stale seek past EOF.
func openTailFile(ctx context.Context, source *logSource, lines int64) (*tail.Tail, error) {
	offset := source.offset
	currentInfo, statErr := os.Stat(source.path)
	if statErr == nil && source.info != nil {
		replaced := !os.SameFile(source.info, currentInfo)
		shrunk := currentInfo.Size() < source.offset || currentInfo.Size() < source.info.Size()
		if replaced || shrunk {
			file, err := os.Open(source.path)
			if err != nil {
				return nil, err
			}
			offset, _, err = seekToLastLine(ctx, file, lines)
			_ = file.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	return tailFile(source.path, newTailConfig(offset, true))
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

func warnUnavailableSources(sources []*logSource, send func(string) error) error {
	for _, source := range sources {
		if source.openErr == nil || source.warned {
			continue
		}
		if err := send("warning: " + source.openErr.Error() + "\n"); err != nil {
			return err
		}
		source.warned = true
	}
	return nil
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
		// The pinned fsnotify Windows implementation can deadlock during
		// cancellation; polling uses the same tail lifecycle without inotify.
		Poll:     runtime.GOOS == "windows",
		Logger:   log.New(io.Discard, "", log.LstdFlags),
		Location: &tail.SeekInfo{Offset: offset, Whence: io.SeekStart},
	}
}

// tailBlockSize is the chunk size used when scanning a log file backwards for the last N lines.
const tailBlockSize = 4096

func seekToLastLine(ctx context.Context, file *os.File, lines int64) (int64, int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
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
	// Fewer lines than requested: start from the beginning and report the real file size.
	return 0, size, nil
}
