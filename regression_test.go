package beam

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// dummyEncoder is a custom Encoder used to assert registry isolation.
type dummyEncoder struct{}

func (dummyEncoder) Marshal(v interface{}) ([]byte, error) { return []byte("dummy"), nil }
func (dummyEncoder) Unmarshal(data []byte, v interface{}) error {
	return nil
}
func (dummyEncoder) ContentType() string { return "application/x-dummy" }

// TestUnknownStatusDoesNotPanic guards against the historical bug where a
// StatusUnknown/StatusWarning response (e.g. via Send) left the status code at
// 0, causing net/http to panic with "invalid WriteHeader code 0".
func TestUnknownStatusDoesNotPanic(t *testing.T) {
	cases := []struct {
		name string
		call func(r *Renderer, w http.ResponseWriter) error
	}{
		{
			name: "Send",
			call: func(r *Renderer, w http.ResponseWriter) error { return r.Send("hi", nil) },
		},
		{
			name: "PushUnknown",
			call: func(r *Renderer, w http.ResponseWriter) error {
				return r.Push(w, Response{Status: StatusUnknown, Message: "x"})
			},
		},
		{
			name: "PushWarning",
			call: func(r *Renderer, w http.ResponseWriter) error {
				return r.Push(w, Response{Status: StatusWarning, Message: "w"})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// httptest.ResponseRecorder enforces valid (3-digit) status codes,
			// reproducing net/http's WriteHeader validation.
			rec := httptest.NewRecorder()
			r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)

			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("unexpected panic writing response: %v", p)
					}
				}()
				if err := tc.call(r, rec); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}()

			if rec.Code < 100 || rec.Code > 999 {
				t.Fatalf("invalid status code written: %d", rec.Code)
			}
		})
	}
}

// TestWithTitleAppearsInOutput ensures the chainable WithTitle value is actually
// emitted in the response (previously it was stored but never read).
func TestWithTitleAppearsInOutput(t *testing.T) {
	tw := &TestWriter{Headers: make(http.Header)}
	r := NewRenderer(Setting{Name: "t"}).WithWriter(tw).WithTitle("MyTitle")

	if err := r.Data("hello", map[string]interface{}{"k": "v"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var resp Response
	if err := json.Unmarshal(tw.Buffer.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Title != "MyTitle" {
		t.Fatalf("expected title %q in output, got %q", "MyTitle", resp.Title)
	}
}

// TestUseEncoderDoesNotLeakToBase verifies copy-on-write registration: adding an
// encoder to a derived renderer must not mutate the original registry.
func TestUseEncoderDoesNotLeakToBase(t *testing.T) {
	base := NewRenderer(Setting{Name: "t"})

	if _, ok := base.encoders.Get("application/x-dummy"); ok {
		t.Fatal("base renderer unexpectedly already has the dummy encoder")
	}

	derived := base.UseEncoder(dummyEncoder{})
	if _, ok := derived.encoders.Get("application/x-dummy"); !ok {
		t.Fatal("derived renderer should have the dummy encoder")
	}
	if _, ok := base.encoders.Get("application/x-dummy"); ok {
		t.Fatal("UseEncoder leaked the registration back to the base renderer")
	}
}

// TestShowErrorConcurrent exercises concurrent WithShowError toggles against
// concurrent renders. Run with -race to verify the atomic state is race-free.
func TestShowErrorConcurrent(t *testing.T) {
	base := NewRenderer(Setting{Name: "t"})

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_ = base.WithShowError(No)
			} else {
				_ = base.WithShowError(Yes)
			}
		}(i)
	}
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each goroutine uses its own writer to avoid a test-side data race
			// on the recorder/download buffer.
			lw := &TestWriter{Headers: make(http.Header)}
			_ = base.WithWriter(lw).Error(errors.New("boom"))
		}()
	}
	wg.Wait()
}

// TestXMLMarshalDoesNotMutateMeta ensures XML encoding of a Response does not
// delete the "system" key from the caller's Meta map.
func TestXMLMarshalDoesNotMutateMeta(t *testing.T) {
	resp := Response{
		Status: StatusSuccessful,
		Meta: map[string]interface{}{
			"system": System{App: "app"},
			"extra":  "value",
		},
	}

	enc := &XMLEncoder{}
	if _, err := enc.Marshal(resp); err != nil {
		t.Fatalf("first marshal failed: %v", err)
	}
	if _, ok := resp.Meta["system"]; !ok {
		t.Fatal("XML Marshal mutated the input: the \"system\" meta key was deleted")
	}

	// A second marshal must still contain the system block.
	out, err := enc.Marshal(resp)
	if err != nil {
		t.Fatalf("second marshal failed: %v", err)
	}
	if !strings.Contains(string(out), "<system>") && !strings.Contains(string(out), "App") {
		t.Fatalf("expected system info in XML output, got: %s", out)
	}
}
