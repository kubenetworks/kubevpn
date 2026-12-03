// Package logfile reads and follows the local user and root daemon log files.
package logfile

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"strings"

	"github.com/hpcloud/tail"

	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

const logFieldConnID = "connID"

// Options controls which local daemon logs are read and which lines are emitted.
type Options struct {
	Follow       bool
	Lines        int32
	ConnectionID string
	Tun          string
	UserPath     string
	RootPath     string
}

// Stream emits recent log lines and optionally follows new lines until ctx is cancelled.
// If only one log cannot be opened, Stream emits a warning and continues with the other.
func Stream(ctx context.Context, opts Options, send func(string) error) error {
	lines := int64(max(opts.Lines, -opts.Lines))
	userLine, userSize, userErr := seekToLastLine(opts.UserPath, lines)
	rootLine, rootSize, rootErr := seekToLastLine(opts.RootPath, lines)
	if userErr != nil && rootErr != nil {
		return errors.Join(userErr, rootErr)
	}
	if userErr != nil {
		userLine, userSize = 0, 0
		if err := send("warning: " + userErr.Error() + "\n"); err != nil {
			return err
		}
		opts.UserPath = ""
	}
	if rootErr != nil {
		rootLine, rootSize = 0, 0
		if err := send("warning: " + rootErr.Error() + "\n"); err != nil {
			return err
		}
		opts.RootPath = ""
	}

	keep := makeLogFilter(opts.ConnectionID, opts.Tun)
	if err := recent(ctx, opts.UserPath, opts.RootPath, userLine, rootLine, keep, send); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	if opts.Follow {
		return tee(ctx, opts.UserPath, opts.RootPath, userSize, rootSize, keep, send)
	}
	return nil
}

// makeLogFilter keeps untagged/shared lines and lines whose tags match. Connection and TUN
// filters are ANDed; only a tag carrying a different whole-token value causes a line to be dropped.
func makeLogFilter(id, tun string) func(string) bool {
	if id == "" && tun == "" {
		return func(string) bool { return true }
	}
	return func(text string) bool {
		if id != "" && strings.Contains(text, logFieldConnID+"=") && !hasField(text, logFieldConnID, id) {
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

func sendLines(ctx context.Context, t *tail.Tail, prefix string, keep func(string) bool, send func(string) error) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-t.Lines:
			if !ok {
				return nil
			}
			if line.Err != nil {
				return line.Err
			}
			if !keep(line.Text) {
				continue
			}
			if err := send(prefix + line.Text + "\n"); err != nil {
				return err
			}
		}
	}
}

func recent(ctx context.Context, userPath, rootPath string, userOffset, rootOffset int64, keep func(string) bool, send func(string) error) error {
	if userPath != "" {
		userFile, err := tail.TailFile(userPath, newTailConfig(userOffset, false))
		if err != nil {
			return err
		}
		defer userFile.Stop()
		if err = sendLines(ctx, userFile, "[USER] ", keep, send); err != nil {
			return err
		}
	}
	if rootPath != "" {
		rootFile, err := tail.TailFile(rootPath, newTailConfig(rootOffset, false))
		if err != nil {
			return err
		}
		defer rootFile.Stop()
		return sendLines(ctx, rootFile, "[ROOT] ", keep, send)
	}
	return nil
}

func tee(ctx context.Context, userPath, rootPath string, userOffset, rootOffset int64, keep func(string) bool, send func(string) error) error {
	var userFile, rootFile *tail.Tail
	var err error
	if userPath != "" {
		userFile, err = tail.TailFile(userPath, newTailConfig(userOffset, true))
		if err != nil {
			return err
		}
		defer userFile.Stop()
	}
	if rootPath != "" {
		rootFile, err = tail.TailFile(rootPath, newTailConfig(rootOffset, true))
		if err != nil {
			return err
		}
		defer rootFile.Stop()
	}

	var userLines, rootLines <-chan *tail.Line
	if userFile != nil {
		userLines = userFile.Lines
	}
	if rootFile != nil {
		rootLines = rootFile.Lines
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-userLines:
			if !ok {
				return nil
			}
			if line.Err != nil {
				return line.Err
			}
			if !keep(line.Text) {
				continue
			}
			if err = send("[USER] " + line.Text + "\n"); err != nil {
				return err
			}
		case line, ok := <-rootLines:
			if !ok {
				return nil
			}
			if line.Err != nil {
				return line.Err
			}
			if !keep(line.Text) {
				continue
			}
			if err = send("[ROOT] " + line.Text + "\n"); err != nil {
				return err
			}
		}
	}
}

// tailBlockSize is the chunk size used when scanning a log file backwards for the last N lines.
const tailBlockSize = 4096

func seekToLastLine(filename string, lines int64) (int64, int64, error) {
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
