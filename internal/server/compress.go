package server

// gzip and conditional requests for this package's own bodies
// (docs/design/web-ui.md#transfer).
//
// Nothing here wraps a ResponseWriter, and that is the property to keep: a body is
// compressed only where a handler hands it over whole, through writeRead or
// staticBody.serve. The event stream, the worker nodes' source and upload endpoints and
// every refusal are written by other code and cannot be compressed or buffered by
// anything in this file.

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// minCompressBytes is the size below which a body is sent as it is: it fits one network
// packet either way, so compressing it buys nothing.
const minCompressBytes = 1400

// writeRead answers 200 with v as JSON, compressed where the client accepts gzip and the
// body is worth it. It is for the READS whose bodies grow with the ledger, and for
// nothing else: a refusal goes through writeJSON or http.Error, and so does any response
// that repeats free text from its request (docs/design/web-ui.md#transfer says why).
func (s *Server) writeRead(w http.ResponseWriter, r *http.Request, what string, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		s.fail(w, what, err)
		return
	}
	body := buf.Bytes()
	h := w.Header()
	h.Set("Content-Type", mediaJSON)
	h.Add("Vary", "Accept-Encoding")
	if len(body) >= minCompressBytes && acceptsGzip(r.Header.Values("Accept-Encoding")) {
		body = gzipped(body, gzip.DefaultCompression)
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// variant is one encoding of a body, with the strong validator of exactly those bytes.
type variant struct {
	encoding string // the Content-Encoding, "" for the plain body
	body     []byte
	etag     string
}

func newVariant(encoding string, body []byte) variant {
	sum := sha256.Sum256(body)
	return variant{encoding: encoding, body: body, etag: `"` + hex.EncodeToString(sum[:16]) + `"`}
}

// staticBody is a body that does not change while the process runs, compressed once.
type staticBody struct {
	contentType string
	identity    variant
	// gzip is nil where compressing is not worth it: a small body, or one of a kind that
	// is compressed already.
	gzip *variant
}

func newStaticBody(contentType string, body []byte) staticBody {
	st := staticBody{contentType: contentType, identity: newVariant("", body)}
	if len(body) >= minCompressBytes && compressible(contentType) {
		if z := gzipped(body, gzip.BestCompression); len(z) < len(body) {
			v := newVariant("gzip", z)
			st.gzip = &v
		}
	}
	return st
}

// serve answers with the encoding the request accepts. With revalidate it also sends that
// encoding's ETag and answers 304 to a request that already holds it; the caller's
// Cache-Control goes out under both statuses. A Range header is ignored, which HTTP
// permits, so the answer is always the whole body.
func (st staticBody) serve(w http.ResponseWriter, r *http.Request, revalidate bool) {
	h := w.Header()
	v := st.identity
	if st.gzip != nil {
		h.Add("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Values("Accept-Encoding")) {
			v = *st.gzip
		}
	}
	if revalidate {
		h.Set("ETag", v.etag)
		if matchesETag(r.Header.Values("If-None-Match"), v.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if v.encoding != "" {
		h.Set("Content-Encoding", v.encoding)
	}
	h.Set("Content-Type", st.contentType)
	h.Set("Content-Length", strconv.Itoa(len(v.body)))
	_, _ = w.Write(v.body)
}

// compressible reports whether a media type this server sends is text. Images and fonts
// are compressed formats already.
func compressible(contentType string) bool {
	media, _, _ := strings.Cut(contentType, ";")
	return strings.HasPrefix(media, "text/") || media == "application/json" || media == "image/svg+xml"
}

func gzipped(body []byte, level int) []byte {
	var buf bytes.Buffer
	// The level is one of the package's constants and a bytes.Buffer does not fail, so
	// there is no error here to report.
	zw, _ := gzip.NewWriterLevel(&buf, level)
	_, _ = zw.Write(body)
	_ = zw.Close()
	return buf.Bytes()
}

// acceptsGzip reports whether an Accept-Encoding header asks for gzip: named, or covered
// by a wildcard where it is not named, with a quality above zero and not below the
// quality the client gave the plain body. No header, and anything unreadable, is no: the
// plain body is always an answer a client can read.
func acceptsGzip(acceptEncoding []string) bool {
	gzipQ, wildcardQ, identityQ := -1.0, -1.0, 0.0
	for _, line := range acceptEncoding {
		for _, part := range strings.Split(line, ",") {
			fields := strings.Split(part, ";")
			q := quality(fields[1:])
			switch strings.ToLower(strings.TrimSpace(fields[0])) {
			case "gzip", "x-gzip":
				gzipQ = max(gzipQ, q)
			case "*":
				wildcardQ = q
			case "identity":
				identityQ = q
			}
		}
	}
	if gzipQ < 0 {
		gzipQ = wildcardQ
	}
	return gzipQ > 0 && gzipQ >= identityQ
}

// quality reads the q parameter among a header element's parameters: 1 where there is
// none, and 0 where it is not a number from 0 to 1.
func quality(params []string) float64 {
	q := 1.0
	for _, param := range params {
		name, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "q") {
			continue
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		// Written so that NaN, which ParseFloat reads, is refused too.
		if err != nil || !(parsed >= 0 && parsed <= 1) {
			parsed = 0
		}
		q = parsed
	}
	return q
}

// matchesETag reports whether an If-None-Match header names etag. The comparison is the
// weak one RFC 9110 asks for here, so a tag a proxy marked W/ still matches.
func matchesETag(ifNoneMatch []string, etag string) bool {
	for _, line := range ifNoneMatch {
		for _, tag := range strings.Split(line, ",") {
			tag = strings.TrimSpace(tag)
			if tag == "*" || strings.TrimPrefix(tag, "W/") == etag {
				return true
			}
		}
	}
	return false
}
