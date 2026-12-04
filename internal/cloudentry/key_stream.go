package cloudentry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func conversationStreamProject(request *http.Request, organization string) tracker.ProjectID {
	if request.Method != http.MethodGet {
		return ""
	}
	path, ok := strings.CutPrefix(request.URL.Path, "/api/v2/organizations/"+organization+"/projects/")
	if !ok {
		return ""
	}
	project, rest, ok := strings.Cut(path, "/conversations/")
	if !ok || project == "" || strings.Contains(project, "/") {
		return ""
	}
	conversation, action, ok := strings.Cut(rest, "/")
	if !ok || conversation == "" || action != "events" {
		return ""
	}
	return tracker.ProjectID(project)
}

type keyStreamWriter struct {
	http.ResponseWriter
	mu         sync.Mutex
	active     int
	idle       chan struct{}
	revoked    bool
	changed    func() bool
	cancel     context.CancelFunc
	interrupt  func()
	logger     *slog.Logger
	trailingLF bool
}

func newKeyStreamWriter(w http.ResponseWriter, cancel context.CancelFunc, logger *slog.Logger) *keyStreamWriter {
	controller := http.NewResponseController(w)
	return &keyStreamWriter{
		ResponseWriter: w,
		cancel:         cancel,
		logger:         logger,
		interrupt: func() {
			if err := controller.SetWriteDeadline(time.Unix(1, 0)); err != nil && !errors.Is(err, http.ErrNotSupported) && logger != nil {
				logger.Debug("interrupt key stream write deadline", "error", err)
			}
		},
	}
}

func (w *keyStreamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *keyStreamWriter) isRevoked() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.revoked {
		return true
	}
	if w.changed != nil && w.changed() {
		w.revoked = true
		return true
	}
	return false
}

func (w *keyStreamWriter) beginIO() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.revoked || (w.changed != nil && w.changed()) {
		w.revoked = true
		return false
	}
	if w.active == 0 {
		w.idle = make(chan struct{})
	}
	w.active++
	return true
}

func (w *keyStreamWriter) endIO() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.active--
	if w.active == 0 && w.idle != nil {
		close(w.idle)
		w.idle = nil
	}
	return w.revoked
}

func (w *keyStreamWriter) invalidate(ctx context.Context) {
	w.mu.Lock()
	w.revoked = true
	cancel := w.cancel
	interrupt := w.interrupt
	idle := w.idle
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if interrupt != nil {
		interrupt()
	}
	if idle == nil {
		return
	}
	if ctx == nil {
		<-idle
		return
	}
	select {
	case <-idle:
	case <-ctx.Done():
	}
}

func (w *keyStreamWriter) writeChunk(chunk []byte) (n int, revoked bool, err error) {
	defer func() {
		revoked = w.endIO()
	}()
	n, err = w.ResponseWriter.Write(chunk)
	return n, false, err
}

func (w *keyStreamWriter) Flush() {
	if !w.beginIO() {
		return
	}
	defer w.endIO()
	if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) && w.logger != nil {
		w.logger.Debug("flush key stream", "error", err)
	}
}

func (w *keyStreamWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		if !w.beginIO() {
			return written, context.Canceled
		}
		end := len(data)
		if w.trailingLF && data[0] == '\n' {
			end = 1
		} else if boundary := bytes.Index(data, []byte("\n\n")); boundary >= 0 {
			end = boundary + 2
		}
		n, revoked, err := w.writeChunk(data[:end])
		written += n
		if err != nil {
			return written, err
		}
		if n != end {
			return written, io.ErrShortWrite
		}
		w.trailingLF = data[end-1] == '\n'
		data = data[end:]
		if revoked {
			return written, context.Canceled
		}
	}
	return written, nil
}
