package boardview

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/requesttiming"
)

var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

func acceptedCodings(header string) (gzipped, identity bool) {
	var gzipQ, identityQ, wildcardQ float64
	var hasGzip, hasIdentity, hasWildcard bool
	for part := range strings.SplitSeq(header, ",") {
		coding, parameters, _ := strings.Cut(strings.TrimSpace(part), ";")
		coding = strings.TrimSpace(coding)
		isGzip := strings.EqualFold(coding, "gzip")
		isIdentity := !isGzip && strings.EqualFold(coding, "identity")
		isWildcard := !isGzip && !isIdentity && coding == "*"
		if !isGzip && !isIdentity && !isWildcard {
			continue
		}
		value := 1.0
		if name, raw, found := strings.Cut(strings.TrimSpace(parameters), "="); found && strings.EqualFold(strings.TrimSpace(name), "q") {
			parsed, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if err != nil {
				continue
			}
			value = parsed
		}
		switch {
		case isGzip:
			gzipQ, hasGzip = value, true
		case isIdentity:
			identityQ, hasIdentity = value, true
		case isWildcard:
			wildcardQ, hasWildcard = value, true
		}
	}
	acceptable := func(value float64, found bool, fallback float64) bool {
		if found {
			return value > 0
		}
		if hasWildcard {
			return wildcardQ > 0
		}
		return fallback > 0
	}
	return acceptable(gzipQ, hasGzip, 0), acceptable(identityQ, hasIdentity, 1)
}

type Encoding uint8

const (
	EncodingUnacceptable Encoding = iota
	EncodingIdentity
	EncodingGzip
)

func NegotiateEncoding(r *http.Request) Encoding {
	gzipped, identity := acceptedCodings(strings.Join(r.Header.Values("Accept-Encoding"), ","))
	switch {
	case gzipped:
		return EncodingGzip
	case identity:
		return EncodingIdentity
	default:
		return EncodingUnacceptable
	}
}

func WriteNotAcceptable(w http.ResponseWriter) {
	w.Header().Add("Vary", "Accept-Encoding")
	w.WriteHeader(http.StatusNotAcceptable)
}

func Respond(w http.ResponseWriter, r *http.Request, status int, value any) error {
	return RespondWithEncoding(w, r, status, value, NegotiateEncoding(r))
}

func RespondWithEncoding(w http.ResponseWriter, r *http.Request, status int, value any, encoding Encoding) error {
	if encoding != EncodingGzip && encoding != EncodingIdentity {
		WriteNotAcceptable(w)
		return nil
	}
	started := time.Now()
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(value); err != nil {
		return fmt.Errorf("encode board response: %w", err)
	}
	header := w.Header()
	header.Add("Vary", "Accept-Encoding")
	header.Set("Content-Type", "application/json")
	payload := body.Bytes()
	if encoding == EncodingGzip {
		var compressed bytes.Buffer
		writer, ok := gzipWriters.Get().(*gzip.Writer)
		if !ok {
			writer = gzip.NewWriter(&compressed)
		} else {
			writer.Reset(&compressed)
		}
		_, err := writer.Write(payload)
		if err == nil {
			err = writer.Close()
		}
		gzipWriters.Put(writer)
		if err != nil {
			return fmt.Errorf("compress board response: %w", err)
		}
		header.Set("Content-Encoding", "gzip")
		payload = compressed.Bytes()
	}
	header.Set("Content-Length", strconv.Itoa(len(payload)))
	if timing := requesttiming.From(r.Context()); timing != nil {
		timing.Encode.Add(int64(time.Since(started)))
	}
	w.WriteHeader(status)
	_, err := w.Write(payload)
	return err
}
