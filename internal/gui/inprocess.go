package gui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"tramline/internal/client"
	"tramline/internal/server"
)

// HandlerFiles is Files for the web GUI: GET and PUT /v1/files/{name} on the server's own
// API handler, in its process, so an upload passes the same checks as one from the
// client, and nothing goes over the network.
func HandlerFiles(api http.Handler) Files { return handlerFiles{api} }

type handlerFiles struct{ api http.Handler }

func (f handlerFiles) File(name string) (server.FileRecord, error) {
	req, err := http.NewRequest(http.MethodGet, "/v1/files/"+url.PathEscape(name), nil)
	if err != nil {
		return server.FileRecord{}, err
	}
	return f.do(req)
}

func (f handlerFiles) PutFile(name string, content io.Reader, size int64, sha256 string) (server.FileRecord, error) {
	req, err := http.NewRequest(http.MethodPut, "/v1/files/"+url.PathEscape(name), content)
	if err != nil {
		return server.FileRecord{}, err
	}
	req.ContentLength = size
	req.Header.Set(server.HashHeader, sha256)
	return f.do(req)
}

func (f handlerFiles) do(req *http.Request) (server.FileRecord, error) {
	var rec server.FileRecord
	w := &bufferedResponse{header: http.Header{}, code: http.StatusOK}
	f.api.ServeHTTP(w, req)
	if w.code == http.StatusNotFound {
		return rec, client.ErrNotFound
	}
	if w.code != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(w.body.Bytes(), &e) == nil && e.Error != "" {
			return rec, fmt.Errorf("%s", e.Error)
		}
		return rec, fmt.Errorf("%d %s", w.code, http.StatusText(w.code))
	}
	return rec, json.Unmarshal(w.body.Bytes(), &rec)
}

// bufferedResponse keeps a short JSON answer from a handler.
type bufferedResponse struct {
	header http.Header
	code   int
	body   bytes.Buffer
	wrote  bool
}

func (b *bufferedResponse) Header() http.Header { return b.header }

func (b *bufferedResponse) WriteHeader(code int) {
	if !b.wrote {
		b.code, b.wrote = code, true
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	return b.body.Write(p)
}
