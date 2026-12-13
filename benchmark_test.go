package beam

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
)

// benchResponseWriter is a minimal http.ResponseWriter so benchmarks measure
// Beam rather than httptest.ResponseRecorder.
type benchResponseWriter struct {
	header http.Header
}

func (w *benchResponseWriter) Header() http.Header { return w.header }

func (w *benchResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

func (w *benchResponseWriter) WriteHeader(int) {}

type benchPayload struct {
	ID     int    `json:"id" xml:"id"`
	Name   string `json:"name" xml:"name"`
	Active bool   `json:"active" xml:"active"`
}

func newBenchRenderer(contentType string) (*Renderer, *benchResponseWriter) {
	w := &benchResponseWriter{header: make(http.Header)}
	r := NewRenderer(Setting{Name: "bench", ContentType: contentType}).WithWriter(w)
	return r, w
}

func BenchmarkPushJSON(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeJSON)
	in := Response{
		Status:  StatusSuccessful,
		Message: "ok",
		Data:    benchPayload{ID: 1, Name: "alice", Active: true},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if err := r.Push(w, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPushJSONWithMetaTagsActions(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeJSON)
	r = r.
		WithMeta("service", "bench").
		WithTag("api").
		WithAction(Action{Name: "self", Href: "/bench"})
	in := Response{
		Status:  StatusSuccessful,
		Message: "ok",
		Data:    benchPayload{ID: 1, Name: "alice", Active: true},
		Meta:    map[string]interface{}{"request_id": "abc"},
		Tags:    []string{"user"},
		Actions: []Action{{Name: "view", Href: "/users/1"}},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if err := r.Push(w, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkErrorWrapped(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeJSON)
	err := fmt.Errorf("db: %w", io.EOF)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if sendErr := r.Error(err); sendErr != nil {
			b.Fatal(sendErr)
		}
	}
}

func BenchmarkXMLError(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeXML)
	err := errors.New("boom")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if sendErr := r.Error(err); sendErr != nil {
			b.Fatal(sendErr)
		}
	}
}

func BenchmarkXMLResponse(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeXML)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if err := r.Msg("ok"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkXMLMapPayload(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeXML)
	payload := map[string]interface{}{"b": "two", "a": 1}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if err := r.Data("ok", payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMaskedError(b *testing.B) {
	err := maskedError{original: errors.New("secret-token")}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = err.Error()
	}
}

func BenchmarkCloneWithStatus(b *testing.B) {
	r, _ := newBenchRenderer(ContentTypeJSON)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = r.WithStatus(http.StatusCreated)
	}
}

func BenchmarkPushJSONParallel(b *testing.B) {
	r, _ := newBenchRenderer(ContentTypeJSON)
	in := Response{
		Status:  StatusSuccessful,
		Message: "ok",
		Data:    benchPayload{ID: 1, Name: "alice", Active: true},
	}

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		w := &benchResponseWriter{header: make(http.Header)}
		for pb.Next() {
			clear(w.header)
			if err := r.Push(w, in); err != nil {
				b.Error(err)
			}
		}
	})
}

func BenchmarkRecordsJSON(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeJSON)
	records := []benchPayload{
		{ID: 1, Name: "alice", Active: true},
		{ID: 2, Name: "bob", Active: false},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if err := r.Records("ok", records); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRecordsJSONVariadic(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeJSON)
	a := benchPayload{ID: 1, Name: "alice", Active: true}
	c := benchPayload{ID: 2, Name: "bob", Active: false}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if err := r.Records("ok", a, c); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDataJSONSlice(b *testing.B) {
	r, w := newBenchRenderer(ContentTypeJSON)
	records := []benchPayload{
		{ID: 1, Name: "alice", Active: true},
		{ID: 2, Name: "bob", Active: false},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		if err := r.Data("ok", records); err != nil {
			b.Fatal(err)
		}
	}
}
