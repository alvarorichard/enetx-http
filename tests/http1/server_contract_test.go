package http_test

import (
	"io"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/httptest"
)

func TestFileErrorClearsSuccessfulRepresentationMetadata(t *testing.T) {
	recorder := httptest.NewRecorder()
	for _, name := range []string{"Cache-Control", "Content-Encoding", "Etag", "Last-Modified"} {
		recorder.Header().Set(name, "successful-representation")
	}

	http.FileServerFS(fstest.MapFS{}).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/missing", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("missing file status=%d", recorder.Code)
	}

	for _, name := range []string{"Cache-Control", "Content-Encoding", "Etag", "Last-Modified"} {
		if got := recorder.Header().Get(name); got != "" {
			t.Fatalf("error retained %s=%q", name, got)
		}
	}
}

func TestMuxRegistrationsAndHeaderOrderWrapperPreserveHandlers(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /local/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.Pattern != "GET /local/{name}" {
			t.Errorf("matched pattern=%q", r.Pattern)
		}

		io.WriteString(w, r.PathValue("name"))
	})
	recorder := httptest.NewRecorder()
	if http.EnableHeaderOrder(recorder) != recorder {
		t.Fatal("foreign ResponseWriter was replaced")
	}

	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/local/surf", nil))
	if recorder.Code != http.StatusOK || recorder.Body.String() != "surf" {
		t.Fatalf("local handler changed: %d %q", recorder.Code, recorder.Body.String())
	}

	previous := http.DefaultServeMux
	http.DefaultServeMux = http.NewServeMux()
	defer func() { http.DefaultServeMux = previous }()
	http.Handle("/handler", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "handler") }))
	http.HandleFunc("/function", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "function") })
	for _, path := range []string{"/handler", "/function"} {
		recorder := httptest.NewRecorder()
		http.DefaultServeMux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Body.String() != strings.TrimPrefix(path, "/") {
			t.Fatalf("global handler changed: %q", recorder.Body.String())
		}
	}
}

func TestChunkedResponsePreservesTrailers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "X-Last")
		w.Write([]byte("body"))
		w.(http.Flusher).Flush()
		w.Header().Set("X-Last", "complete")
	}))
	defer server.Close()
	client := server.Client()
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "body" || response.Trailer.Get("X-Last") != "complete" {
		t.Fatalf("chunked response/trailer changed: body=%q trailer=%v err=%v", body, response.Trailer, err)
	}
}
