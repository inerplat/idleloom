package podnode

import (
	"bytes"
	"context"
	"io"
	"os"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/node/api"
)

// logPollInterval is how often a followed log is checked for new output.
const logPollInterval = 200 * time.Millisecond

// openLog returns a reader over a container's log file. Containers write
// their output straight to the file, so there are no per-line timestamps:
// tail, limitBytes and follow are honoured, while since and timestamps are
// not available.
func openLog(ctx context.Context, path string, options api.ContainerLogOpts, running func() bool) (io.ReadCloser, error) {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		if !options.Follow {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
	} else if err != nil {
		return nil, err
	}
	if file != nil && options.Tail > 0 {
		offset, err := tailOffset(file, options.Tail)
		if err != nil {
			_ = file.Close()
			return nil, err
		}
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
	var reader io.ReadCloser = &logReader{ctx: ctx, path: path, file: file, follow: options.Follow, running: running}
	if options.LimitBytes > 0 {
		reader = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(reader, int64(options.LimitBytes)), reader}
	}
	return reader, nil
}

// tailOffset finds where the last lines of the file begin.
func tailOffset(file *os.File, lines int) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	const chunk = 64 << 10
	position := info.Size()
	buffer := make([]byte, chunk)
	found := 0
	first := true
	for position > 0 {
		size := int64(chunk)
		if position < size {
			size = position
		}
		position -= size
		if _, err := file.ReadAt(buffer[:size], position); err != nil && err != io.EOF {
			return 0, err
		}
		for index := size - 1; index >= 0; index-- {
			if buffer[index] != '\n' {
				continue
			}
			// The newline that ends the file closes the last line rather
			// than starting another.
			if first && position+index == info.Size()-1 {
				first = false
				continue
			}
			found++
			if found == lines {
				return position + index + 1, nil
			}
		}
		first = false
	}
	return 0, nil
}

// logReader reads a log file and, when following, keeps waiting for more
// output until the container's Pod stops or the caller goes away. A restart
// replaces the file, which the reader notices and follows.
type logReader struct {
	ctx     context.Context
	path    string
	file    *os.File
	follow  bool
	running func() bool
}

func (r *logReader) Read(buffer []byte) (int, error) {
	for {
		if r.file != nil {
			count, err := r.file.Read(buffer)
			if count > 0 {
				return count, nil
			}
			if err != nil && err != io.EOF {
				return 0, err
			}
		}
		if !r.follow {
			return 0, io.EOF
		}
		stopped := !r.running()
		if r.reopened() {
			continue
		}
		if stopped {
			return 0, io.EOF
		}
		select {
		case <-r.ctx.Done():
			return 0, io.EOF
		case <-time.After(logPollInterval):
		}
	}
}

// reopened switches to the file now at the log path when it is not the one
// being read, and reports whether it did.
func (r *logReader) reopened() bool {
	current, err := os.Stat(r.path)
	if err != nil {
		return false
	}
	if r.file != nil {
		if open, err := r.file.Stat(); err == nil && os.SameFile(open, current) {
			return false
		}
	}
	file, err := os.Open(r.path)
	if err != nil {
		return false
	}
	if r.file != nil {
		_ = r.file.Close()
	}
	r.file = file
	return true
}

func (r *logReader) Close() error {
	if r.file == nil {
		return nil
	}
	return r.file.Close()
}
