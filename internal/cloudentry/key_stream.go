package cloudentry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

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
	changed    func() bool
	trailingLF bool
}

func (w *keyStreamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *keyStreamWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		if w.changed() {
			return written, context.Canceled
		}
		end := len(data)
		if w.trailingLF && data[0] == '\n' {
			end = 1
		} else if boundary := bytes.Index(data, []byte("\n\n")); boundary >= 0 {
			end = boundary + 2
		}
		n, err := w.ResponseWriter.Write(data[:end])
		written += n
		if err != nil {
			return written, err
		}
		if n != end {
			return written, io.ErrShortWrite
		}
		w.trailingLF = data[end-1] == '\n'
		data = data[end:]
	}
	return written, nil
}
