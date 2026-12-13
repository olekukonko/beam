package beam

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/olekukonko/beam/hauler"
)

// TestProcessErrorsPreservesChain ensures processErrors no longer strips one
// layer of user context from wrapped errors.
func TestProcessErrorsPreservesChain(t *testing.T) {
	tests := []struct {
		name       string
		send       func(*Renderer) error
		wantStatus int
		wantError  string
	}{
		{
			name:       "non-fatal wrapped",
			send:       func(r *Renderer) error { return r.Error(fmt.Errorf("db: %w", io.EOF)) },
			wantStatus: http.StatusBadRequest,
			wantError:  "db: EOF",
		},
		{
			name:       "fatal wrapped",
			send:       func(r *Renderer) error { return r.Fatal(fmt.Errorf("db: %w", io.EOF)) },
			wantStatus: http.StatusInternalServerError,
			wantError:  "db: EOF",
		},
		{
			name: "fatal marker with context",
			send: func(r *Renderer) error {
				return r.Error(fmt.Errorf("query failed: %w", ToFatal(io.EOF)))
			},
			wantStatus: http.StatusInternalServerError,
			wantError:  "query failed: EOF",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
			if err := tc.send(r); err != nil {
				t.Fatalf("send failed: %v", err)
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			var resp Response
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if len(resp.Errors) != 1 {
				t.Fatalf("errors = %v, want one entry", resp.Errors)
			}
			if got := resp.Errors[0].Error(); got != tc.wantError {
				t.Fatalf("error = %q, want %q", got, tc.wantError)
			}
		})
	}
}

// TestPushHonorsResponseFields ensures Response.Meta/Tags/Actions are used,
// are merged with the renderer configuration, and never mutated by pooling.
func TestPushHonorsResponseFields(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).
		WithWriter(rec).
		WithMeta("shared", "renderer").
		WithMeta("renderer-only", "r").
		WithTag("renderer-tag").
		WithAction(Action{Name: "renderer-action"})

	in := Response{
		Status: StatusSuccessful,
		Meta: map[string]interface{}{
			"shared":        "response",
			"response-only": "x",
		},
		Tags:    []string{"response-tag"},
		Actions: []Action{{Name: "response-action"}},
	}
	if err := r.Push(rec, in); err != nil {
		t.Fatalf("push failed: %v", err)
	}

	var got Response
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Meta["shared"] != "response" {
		t.Fatalf("meta shared = %v, want response value", got.Meta["shared"])
	}
	if got.Meta["renderer-only"] != "r" || got.Meta["response-only"] != "x" {
		t.Fatalf("meta not merged: %v", got.Meta)
	}
	if len(got.Tags) != 2 || got.Tags[0] != "renderer-tag" || got.Tags[1] != "response-tag" {
		t.Fatalf("tags = %v, want [renderer-tag response-tag]", got.Tags)
	}
	if len(got.Actions) != 2 || got.Actions[0].Name != "renderer-action" || got.Actions[1].Name != "response-action" {
		t.Fatalf("actions = %v, want both actions", got.Actions)
	}

	// The pooled response is cleared by putResponse; the caller's values must
	// survive that reset.
	if in.Meta["shared"] != "response" || in.Meta["response-only"] != "x" {
		t.Fatalf("caller meta was mutated: %v", in.Meta)
	}
	if len(in.Tags) != 1 || in.Tags[0] != "response-tag" {
		t.Fatalf("caller tags were mutated: %v", in.Tags)
	}
	if len(in.Actions) != 1 || in.Actions[0].Name != "response-action" {
		t.Fatalf("caller actions were mutated: %v", in.Actions)
	}
}

// TestHelpersPreserveExplicitStatus ensures helper methods do not overwrite a
// status configured with WithStatus.
func TestHelpersPreserveExplicitStatus(t *testing.T) {
	tests := []struct {
		name   string
		status int
		call   func(*Renderer) error
	}{
		{"Data", http.StatusCreated, func(r *Renderer) error { return r.Data("x", 1) }},
		{"Msg", http.StatusCreated, func(r *Renderer) error { return r.Msg("x") }},
		{"Pending", http.StatusCreated, func(r *Renderer) error { return r.Pending("x", nil) }},
		{"Error", http.StatusUnprocessableEntity, func(r *Renderer) error { return r.Error(errors.New("x")) }},
		{"Warning", http.StatusUnprocessableEntity, func(r *Renderer) error { return r.Warning(errors.New("x")) }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := NewRenderer(Setting{Name: "t"}).WithWriter(rec).WithStatus(tc.status)
			if err := tc.call(r); err != nil {
				t.Fatalf("call failed: %v", err)
			}
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
		})
	}
}

// TestXMLResponseShapes covers errors, map payloads, nested metadata, actions,
// and deterministic map ordering.
func TestXMLResponseShapes(t *testing.T) {
	t.Run("errors", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t", ContentType: ContentTypeXML}).WithWriter(rec)
		if err := r.Error(errors.New("boom")); err != nil {
			t.Fatalf("error call failed: %v", err)
		}
		out := rec.Body.String()
		if !strings.Contains(out, "<errors><error>boom</error></errors>") {
			t.Fatalf("errors missing or malformed: %s", out)
		}
	})

	t.Run("map payload", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t", ContentType: ContentTypeXML}).WithWriter(rec)
		if err := r.Data("ok", map[string]interface{}{"b": 2, "a": 1}); err != nil {
			t.Fatalf("data call failed: %v", err)
		}
		out := rec.Body.String()
		if !strings.Contains(out, "<data><a>1</a><b>2</b></data>") {
			t.Fatalf("map payload not encoded deterministically: %s", out)
		}
	})

	t.Run("nested meta", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t", ContentType: ContentTypeXML}).
			WithWriter(rec).
			WithMeta("nested", map[string]interface{}{"a": 1}).
			WithMeta("plain", "x")
		if err := r.Msg("ok"); err != nil {
			t.Fatalf("msg call failed: %v", err)
		}
		out := rec.Body.String()
		if !strings.Contains(out, "<meta><nested><a>1</a></nested><plain>x</plain></meta>") {
			t.Fatalf("nested meta malformed: %s", out)
		}
	})

	t.Run("actions", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t", ContentType: ContentTypeXML}).WithWriter(rec)
		err := r.WithAction(Action{
			Name:       "view",
			Method:     "GET",
			Href:       "/users/1",
			Parameters: map[string]interface{}{"id": 1},
			Headers:    map[string]string{"X-Token": "y"},
		}).Msg("ok")
		if err != nil {
			t.Fatalf("action call failed: %v", err)
		}
		out := rec.Body.String()
		if !strings.Contains(out, "<actions><name>view</name>") ||
			!strings.Contains(out, "<parameters><id>1</id></parameters>") ||
			!strings.Contains(out, "<headers><X-Token>y</X-Token></headers>") {
			t.Fatalf("actions malformed: %s", out)
		}
	})

	t.Run("top-level map deterministic", func(t *testing.T) {
		enc := &XMLEncoder{}
		first, err := enc.Marshal(map[string]interface{}{"b": 2, "a": 1})
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		second, err := enc.Marshal(map[string]interface{}{"a": 1, "b": 2})
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		if string(first) != string(second) || !strings.Contains(string(first), "<a>1</a><b>2</b>") {
			t.Fatalf("non-deterministic output: %q vs %q", first, second)
		}
	})
}

// testRecord is a typed record used to verify that typed slices work without
// conversion to []interface{}.
type testRecord struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// TestRecordsVariadicForms verifies the exact records normalization rules.
func TestRecordsVariadicForms(t *testing.T) {
	tests := []struct {
		name string
		call func(*Renderer) error
		want int
	}{
		{"empty", func(r *Renderer) error { return r.Records("ok") }, 0},
		{"single record", func(r *Renderer) error { return r.Records("ok", testRecord{ID: 1, Name: "a"}) }, 1},
		{"multiple records", func(r *Renderer) error {
			return r.Records("ok", testRecord{ID: 1, Name: "a"}, testRecord{ID: 2, Name: "b"})
		}, 2},
		{"typed slice", func(r *Renderer) error {
			return r.Records("ok", []testRecord{{ID: 1, Name: "a"}, {ID: 2, Name: "b"}})
		}, 2},
		{"single map", func(r *Renderer) error {
			return r.Records("ok", map[string]interface{}{"id": 1})
		}, 1},
		{"single scalar", func(r *Renderer) error { return r.Records("ok", "x") }, 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
			if err := tc.call(r); err != nil {
				t.Fatalf("records call failed: %v", err)
			}

			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			recordsRaw, ok := raw["records"]
			if !ok {
				t.Fatalf("missing records field: %s", rec.Body.String())
			}
			if _, ok := raw["data"]; ok {
				t.Fatalf("records unexpectedly wrote data: %s", rec.Body.String())
			}
			if _, ok := raw["info"]; ok {
				t.Fatalf("records unexpectedly wrote info: %s", rec.Body.String())
			}

			var items []json.RawMessage
			if err := json.Unmarshal(recordsRaw, &items); err != nil {
				t.Fatalf("records is not an array: %v (%s)", err, recordsRaw)
			}
			if len(items) != tc.want {
				t.Fatalf("records length = %d, want %d (%s)", len(items), tc.want, recordsRaw)
			}
		})
	}
}

// TestRecordsInvalid ensures non-collection inputs are rejected before writing.
func TestRecordsInvalid(t *testing.T) {
	tests := []struct {
		name string
		call func(*Renderer) error
	}{
		{"nil", func(r *Renderer) error { return r.Records("ok", nil) }},
		{"bytes", func(r *Renderer) error { return r.Records("ok", []byte("abc")) }},
		{"byte array", func(r *Renderer) error { return r.Records("ok", [3]byte{'a', 'b', 'c'}) }},
		{"multiple slices", func(r *Renderer) error {
			return r.Records("ok", []testRecord{{ID: 1}}, []testRecord{{ID: 2}})
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
			err := tc.call(r)
			if !errors.Is(err, ErrInvalidRecords) {
				t.Fatalf("error = %v, want ErrInvalidRecords", err)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("invalid records wrote a body: %s", rec.Body.String())
			}
		})
	}
}

// TestPushRecordsValidation ensures direct Response use cannot emit a
// non-array under "records".
func TestPushRecordsValidation(t *testing.T) {
	invalid := []interface{}{
		map[string]interface{}{"id": 1},
		testRecord{ID: 1},
		"x",
		[]byte("abc"),
	}
	for _, records := range invalid {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
		err := r.Push(rec, Response{Status: StatusSuccessful, Records: records})
		if !errors.Is(err, ErrInvalidRecords) {
			t.Fatalf("records %T: error = %v, want ErrInvalidRecords", records, err)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("records %T: invalid records wrote a body: %s", records, rec.Body.String())
		}
	}
}

// TestDataRemainsComposite locks in the distinction: composite payloads with
// multiple datasets stay under "data" and do not become "records".
func TestDataRemainsComposite(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	payload := map[string]interface{}{
		"game":   "arcade",
		"people": []testRecord{{ID: 1, Name: "a"}},
		"tables": []string{"t1", "t2"},
	}
	if err := r.Data("online", payload); err != nil {
		t.Fatalf("data call failed: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["records"]; ok {
		t.Fatalf("composite data unexpectedly wrote records: %s", rec.Body.String())
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw["data"], &data); err != nil {
		t.Fatalf("data is not an object: %v", err)
	}
	if _, ok := data["people"]; !ok {
		t.Fatalf("people missing from composite data: %s", raw["data"])
	}
	if _, ok := data["tables"]; !ok {
		t.Fatalf("tables missing from composite data: %s", raw["data"])
	}
}

// TestRecordsAndDataTogether verifies both slots can coexist in one response.
func TestRecordsAndDataTogether(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	err := r.Push(rec, Response{
		Status:  StatusSuccessful,
		Data:    map[string]interface{}{"game": "arcade"},
		Records: []testRecord{{ID: 1, Name: "a"}},
	})
	if err != nil {
		t.Fatalf("push failed: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["data"]; !ok {
		t.Fatalf("missing data: %s", rec.Body.String())
	}
	if _, ok := raw["records"]; !ok {
		t.Fatalf("missing records: %s", rec.Body.String())
	}
}

// TestRecordsXML ensures records participate in XML output as well.
func TestRecordsXML(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t", ContentType: ContentTypeXML}).WithWriter(rec)
	if err := r.Records("ok", []testRecord{{ID: 1, Name: "a"}}); err != nil {
		t.Fatalf("records call failed: %v", err)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "<records>") || !strings.Contains(out, "<ID>1</ID>") {
		t.Fatalf("records missing from XML: %s", out)
	}
}

// TestRecordsRespectsExplicitStatus ensures the new helper follows WithStatus.
func TestRecordsRespectsExplicitStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec).WithStatus(http.StatusCreated)
	if err := r.Records("ok", []testRecord{{ID: 1}}); err != nil {
		t.Fatalf("records call failed: %v", err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
}

// TestHeaderTargetWriter ensures headers follow the writer passed to Push
// instead of a stale default HTTP writer.
func TestHeaderTargetWriter(t *testing.T) {
	defaultRec := httptest.NewRecorder()
	targetRec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(defaultRec)

	if err := r.Push(targetRec, Response{Status: StatusSuccessful, Message: "x"}); err != nil {
		t.Fatalf("push failed: %v", err)
	}
	if got := targetRec.Header().Get(HeaderContentType); got != ContentTypeJSON {
		t.Fatalf("target content type = %q, want %q", got, ContentTypeJSON)
	}
	if got := defaultRec.Header().Get(HeaderContentType); got != "" {
		t.Fatalf("default writer unexpectedly received content type %q", got)
	}
	if targetRec.Code != http.StatusOK {
		t.Fatalf("target status = %d, want 200", targetRec.Code)
	}
	if defaultRec.Body.Len() != 0 {
		t.Fatalf("default writer unexpectedly received body %q", defaultRec.Body.String())
	}
}

// TestMaskedErrorUTF8 ensures redaction truncates by runes, not bytes.
func TestMaskedErrorUTF8(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"ascii", "abcdef", "abcd [REDACTED]"},
		{"short", "abc", "abc [REDACTED]"},
		{"empty", "", "[REDACTED]"},
		{"multibyte", "日本語テスト", "日本語テ [REDACTED]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := maskedError{original: errors.New(tc.in)}.Error()
			if got != tc.want {
				t.Fatalf("masked = %q, want %q", got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("masked value is not valid UTF-8: %q", got)
			}
		})
	}
}

// TestDisableHeaders verifies the explicit construction-time opt-out.
func TestDisableHeaders(t *testing.T) {
	if r := NewRenderer(Setting{}); !r.s.EnableHeaders {
		t.Fatal("headers should be enabled by default")
	}
	if r := NewRenderer(Setting{DisableHeaders: true}); r.s.EnableHeaders {
		t.Fatal("DisableHeaders should turn headers off")
	}
	if r := NewRenderer(Setting{EnableHeaders: true}); !r.s.EnableHeaders {
		t.Fatal("EnableHeaders should keep headers on")
	}
}

// TestShowErrorIsolation ensures WithShowError no longer leaks into renderers
// derived from the receiver.
func TestShowErrorIsolation(t *testing.T) {
	base := NewRenderer(Setting{Name: "t"})
	child := base.WithWriter(httptest.NewRecorder())

	if err := child.WithShowError(No); err != nil {
		t.Fatalf("WithShowError failed: %v", err)
	}
	if !base.showErrorEnabled() {
		t.Fatal("base renderer was affected by child.WithShowError")
	}
	if child.showErrorEnabled() {
		t.Fatal("child renderer did not record its own state")
	}

	// Changing the base must not retroactively affect an existing child.
	if err := base.WithShowError(No); err != nil {
		t.Fatalf("WithShowError failed: %v", err)
	}
	if child.showErrorEnabled() {
		t.Fatal("existing child changed after base.WithShowError")
	}

	// A new clone inherits the current base state.
	inherited := base.WithWriter(httptest.NewRecorder())
	if inherited.showErrorEnabled() {
		t.Fatal("new clone did not inherit the base state")
	}

	// Toggling the base back on must still leave the old child and the earlier
	// snapshot alone.
	if err := base.WithShowError(Yes); err != nil {
		t.Fatalf("WithShowError failed: %v", err)
	}
	if !base.showErrorEnabled() {
		t.Fatal("base state was not restored")
	}
	if inherited.showErrorEnabled() {
		t.Fatal("earlier clone changed after base.WithShowError")
	}
	if child.showErrorEnabled() {
		t.Fatal("existing child changed after second base.WithShowError")
	}
	restored := base.WithWriter(httptest.NewRecorder())
	if !restored.showErrorEnabled() {
		t.Fatal("new clone did not inherit the restored base state")
	}
}

// TestContentTypeParameters ensures request parsers accept media type
// parameters and reject unrelated types.
func TestContentTypeParameters(t *testing.T) {
	r := NewRenderer(Setting{Name: "t"})

	t.Run("json charset", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`))
		req.Header.Set(HeaderContentType, "application/json; charset=utf-8")
		var v map[string]interface{}
		if err := r.JSON(req, &v); err != nil {
			t.Fatalf("JSON rejected charset parameter: %v", err)
		}
		if v["a"] != float64(1) {
			t.Fatalf("unexpected body: %v", v)
		}
	})

	t.Run("xml charset", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`<root><a>1</a></root>`))
		req.Header.Set(HeaderContentType, "text/xml; charset=utf-8")
		var v struct {
			A int `xml:"a"`
		}
		if err := r.XML(req, &v); err != nil {
			t.Fatalf("XML rejected charset parameter: %v", err)
		}
		if v.A != 1 {
			t.Fatalf("unexpected body: %+v", v)
		}
	})

	t.Run("form charset", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("a=b"))
		req.Header.Set(HeaderContentType, "application/x-www-form-urlencoded; charset=utf-8")
		var v map[string]string
		if err := r.Form(req, &v); err != nil {
			t.Fatalf("Form rejected charset parameter: %v", err)
		}
		if v["a"] != "b" {
			t.Fatalf("unexpected body: %v", v)
		}
	})

	t.Run("json case insensitive", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":2}`))
		req.Header.Set(HeaderContentType, "Application/JSON; Charset=UTF-8")
		var v map[string]interface{}
		if err := r.JSON(req, &v); err != nil {
			t.Fatalf("JSON rejected case-insensitive media type: %v", err)
		}
		if v["a"] != float64(2) {
			t.Fatalf("unexpected body: %v", v)
		}
	})

	t.Run("unrelated json type", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		req.Header.Set(HeaderContentType, "application/json-patch+json")
		var v map[string]interface{}
		err := r.JSON(req, &v)
		if !errors.Is(err, hauler.ErrUnsupportedContentType) {
			t.Fatalf("error = %v, want unsupported content type", err)
		}
	})
}

// TestDefaultHTTPStatus locks down the single status mapping table.
func TestDefaultHTTPStatus(t *testing.T) {
	tests := map[string]int{
		StatusSuccessful: http.StatusOK,
		StatusUnknown:    http.StatusOK,
		StatusPending:    http.StatusAccepted,
		StatusError:      http.StatusBadRequest,
		StatusWarning:    http.StatusBadRequest,
		StatusFatal:      http.StatusInternalServerError,
		"custom":         http.StatusOK,
	}
	for status, want := range tests {
		if got := defaultHTTPStatus(status); got != want {
			t.Errorf("defaultHTTPStatus(%q) = %d, want %d", status, got, want)
		}
	}
}

// TestCallbackMetadata ensures Title and Tags reach registered callbacks.
func TestCallbackMetadata(t *testing.T) {
	var got CallbackData
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).
		WithWriter(rec).
		WithTitle("MyTitle").
		WithTag("alpha", "beta").
		WithCallback(func(data CallbackData) { got = data })

	if err := r.Data("ok", 1); err != nil {
		t.Fatalf("data call failed: %v", err)
	}
	if got.Title != "MyTitle" {
		t.Fatalf("callback title = %q, want MyTitle", got.Title)
	}
	if len(got.Tags) != 2 || got.Tags[0] != "alpha" || got.Tags[1] != "beta" {
		t.Fatalf("callback tags = %v, want [alpha beta]", got.Tags)
	}
}

// TestResponseArity locks down the Response helper's payload dispatch rule.
func TestResponseArity(t *testing.T) {
	info := map[string]interface{}{"trace": "abc"}
	tests := []struct {
		name        string
		call        func(*Renderer) error
		wantData    bool
		wantRecords int // -1 means the field must be absent
		wantErr     bool
	}{
		{
			name:        "info only",
			call:        func(r *Renderer) error { return r.Response("ok", info) },
			wantRecords: -1,
		},
		{
			name:        "one object",
			call:        func(r *Renderer) error { return r.Response("ok", info, testRecord{ID: 1, Name: "a"}) },
			wantData:    true,
			wantRecords: -1,
		},
		{
			name:        "one slice is data",
			call:        func(r *Renderer) error { return r.Response("ok", info, []testRecord{{ID: 1, Name: "a"}}) },
			wantData:    true,
			wantRecords: -1,
		},
		{
			name: "multiple records",
			call: func(r *Renderer) error {
				return r.Response("ok", info, testRecord{ID: 1, Name: "a"}, testRecord{ID: 2, Name: "b"})
			},
			wantRecords: 2,
		},
		{
			name: "multiple maps",
			call: func(r *Renderer) error {
				return r.Response("ok", info, map[string]interface{}{"id": 1}, map[string]interface{}{"id": 2})
			},
			wantRecords: 2,
		},
		{
			name: "multiple with nested slice",
			call: func(r *Renderer) error {
				return r.Response("ok", info, []testRecord{{ID: 1}}, testRecord{ID: 2})
			},
			wantErr: true,
		},
		{
			name: "multiple with nil",
			call: func(r *Renderer) error {
				return r.Response("ok", info, nil, testRecord{ID: 2})
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
			err := tc.call(r)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidRecords) {
					t.Fatalf("error = %v, want ErrInvalidRecords", err)
				}
				if rec.Body.Len() != 0 {
					t.Fatalf("invalid payload wrote a body: %s", rec.Body.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("call failed: %v", err)
			}

			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if _, ok := raw["info"]; !ok {
				t.Fatalf("missing info: %s", rec.Body.String())
			}
			if tc.wantData {
				if _, ok := raw["data"]; !ok {
					t.Fatalf("missing data: %s", rec.Body.String())
				}
			} else if _, ok := raw["data"]; ok {
				t.Fatalf("unexpected data: %s", rec.Body.String())
			}
			if tc.wantRecords < 0 {
				if _, ok := raw["records"]; ok {
					t.Fatalf("unexpected records: %s", rec.Body.String())
				}
				return
			}
			recordsRaw, ok := raw["records"]
			if !ok {
				t.Fatalf("missing records: %s", rec.Body.String())
			}
			var items []json.RawMessage
			if err := json.Unmarshal(recordsRaw, &items); err != nil {
				t.Fatalf("records is not an array: %v", err)
			}
			if len(items) != tc.wantRecords {
				t.Fatalf("records length = %d, want %d", len(items), tc.wantRecords)
			}
		})
	}
}

// TestResponseArityRespectsStatus ensures the variadic form keeps WithStatus.
func TestResponseArityRespectsStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec).WithStatus(http.StatusCreated)
	if err := r.Response("ok", nil, testRecord{ID: 1}, testRecord{ID: 2}); err != nil {
		t.Fatalf("response call failed: %v", err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
}
