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

// testRecord is a typed row used to verify collection payloads.
type testRecord struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// TestCollectionsMultipleGroups verifies multiple collections, shared context,
// and independent per-collection info/data.
func TestCollectionsMultipleGroups(t *testing.T) {
	games := []testRecord{{ID: 1, Name: "game"}}
	people := []testRecord{{ID: 2, Name: "person"}}
	following := []testRecord{{ID: 3, Name: "following"}}
	info := map[string]string{"game": "whot"}

	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	err := r.CollectionsWithInfo("online", info,
		Collection{Name: "games", Info: map[string]int{"total": 100}, Data: games},
		Collection{Name: "people", Info: map[string]int{"total": 20}, Data: people},
		Collection{Name: "following", Info: map[string]int{"total": 5}, Data: following},
	)
	if err != nil {
		t.Fatalf("collections call failed: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["data"]; ok {
		t.Fatalf("collections unexpectedly wrote top-level data: %s", rec.Body.String())
	}
	var gotInfo map[string]string
	if err := json.Unmarshal(raw["info"], &gotInfo); err != nil || gotInfo["game"] != "whot" {
		t.Fatalf("shared info not preserved: %v (%s)", err, raw["info"])
	}

	var cols []struct {
		Name string         `json:"name"`
		Info map[string]int `json:"info"`
		Data []testRecord   `json:"data"`
	}
	if err := json.Unmarshal(raw["collections"], &cols); err != nil {
		t.Fatalf("collections is not an array: %v", err)
	}
	if len(cols) != 3 {
		t.Fatalf("collections length = %d, want 3", len(cols))
	}
	want := []struct {
		name  string
		total int
		id    int
	}{
		{"games", 100, 1},
		{"people", 20, 2},
		{"following", 5, 3},
	}
	for i, w := range want {
		if cols[i].Name != w.name {
			t.Fatalf("collection %d name = %q, want %q", i, cols[i].Name, w.name)
		}
		if cols[i].Info["total"] != w.total {
			t.Fatalf("collection %q total = %d, want %d", w.name, cols[i].Info["total"], w.total)
		}
		if len(cols[i].Data) != 1 || cols[i].Data[0].ID != w.id {
			t.Fatalf("collection %q data not preserved: %+v", w.name, cols[i].Data)
		}
	}
}

// TestCollectionsNoSharedInfoVerifies that Collections omits top-level info
// when no shared context is supplied.
func TestCollectionsNoSharedInfo(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	err := r.Collections("ok",
		Collection{Name: "people", Info: map[string]int{"total": 2}, Data: []testRecord{{ID: 1}}},
		Collection{Name: "tables", Info: map[string]int{"total": 1}, Data: []testRecord{{ID: 2}}},
	)
	if err != nil {
		t.Fatalf("collections call failed: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["info"]; ok {
		t.Fatalf("Collections wrote top-level info: %s", rec.Body.String())
	}
	if _, ok := raw["collections"]; !ok {
		t.Fatalf("missing collections: %s", rec.Body.String())
	}
}

// TestCollectionsZeroAndOne verifies the non-blank behavior for 0/1.
func TestCollectionsZeroAndOne(t *testing.T) {
	t.Run("zero", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
		if err := r.Collections("ok"); err != nil {
			t.Fatalf("zero collections returned error: %v", err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if _, ok := raw["data"]; ok {
			t.Fatalf("zero collections wrote data: %s", rec.Body.String())
		}
		if _, ok := raw["collections"]; ok {
			t.Fatalf("zero collections wrote collections: %s", rec.Body.String())
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})

	t.Run("one", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
		err := r.Collections("ok", Collection{
			Name: "rows",
			Info: map[string]int{"total": 1},
			Data: []testRecord{{ID: 1}},
		})
		if err != nil {
			t.Fatalf("one collection returned error: %v", err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if _, ok := raw["collections"]; ok {
			t.Fatalf("one collection unexpectedly wrote collections: %s", rec.Body.String())
		}
		if _, ok := raw["data"]; !ok {
			t.Fatalf("one collection missing top-level data: %s", rec.Body.String())
		}
		var info map[string]int
		if err := json.Unmarshal(raw["info"], &info); err != nil || info["total"] != 1 {
			t.Fatalf("collection info not promoted: %v (%s)", err, raw["info"])
		}
	})

	t.Run("one unnamed", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
		if err := r.Collections("ok", Collection{Data: []testRecord{{ID: 1}}}); err != nil {
			t.Fatalf("unnamed single collection returned error: %v", err)
		}
	})

	t.Run("one with shared info", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
		err := r.CollectionsWithInfo("ok", map[string]string{"game": "whot"},
			Collection{Name: "rows", Info: map[string]int{"total": 1}, Data: []testRecord{{ID: 1}}},
		)
		if err != nil {
			t.Fatalf("single collection with info returned error: %v", err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		var info map[string]string
		if err := json.Unmarshal(raw["info"], &info); err != nil || info["game"] != "whot" {
			t.Fatalf("shared info not used: %v (%s)", err, raw["info"])
		}
		if _, ok := raw["collections"]; ok {
			t.Fatalf("single collection wrote collections: %s", rec.Body.String())
		}
	})
}

// TestCollectionsInvalid verifies name, data, and shape validation.
func TestCollectionsInvalid(t *testing.T) {
	valid := Collection{Name: "other", Data: []testRecord{{ID: 2}}}
	tests := []struct {
		name    string
		cols    []Collection
		wantErr error
	}{
		{
			name:    "empty name",
			cols:    []Collection{{Name: "   ", Data: []testRecord{{ID: 1}}}, valid},
			wantErr: ErrInvalidCollection,
		},
		{
			name: "duplicate names",
			cols: []Collection{
				{Name: "rows", Data: []testRecord{{ID: 1}}},
				{Name: " rows ", Data: []testRecord{{ID: 2}}},
			},
			wantErr: ErrDuplicateCollection,
		},
		{
			name: "case-insensitive duplicate names",
			cols: []Collection{
				{Name: "People", Data: []testRecord{{ID: 1}}},
				{Name: "people", Data: []testRecord{{ID: 2}}},
			},
			wantErr: ErrDuplicateCollection,
		},
		{
			name:    "nil data",
			cols:    []Collection{{Name: "rows", Data: nil}, valid},
			wantErr: ErrInvalidCollection,
		},
		{
			name:    "typed nil data",
			cols:    []Collection{{Name: "rows", Data: []testRecord(nil)}, valid},
			wantErr: ErrInvalidCollection,
		},
		{
			name:    "non-slice data",
			cols:    []Collection{{Name: "rows", Data: map[string]int{"id": 1}}, valid},
			wantErr: ErrInvalidCollection,
		},
		{
			name:    "byte slice data",
			cols:    []Collection{{Name: "rows", Data: []byte("abc")}, valid},
			wantErr: ErrInvalidCollection,
		},
		{
			name:    "single non-slice data",
			cols:    []Collection{{Name: "rows", Data: map[string]int{"id": 1}}},
			wantErr: ErrInvalidCollection,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
			err := r.Collections("ok", tc.cols...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("invalid collections wrote a body: %s", rec.Body.String())
			}
		})
	}
}

// TestCollectionsTrimAndEmptyData verifies name trimming and empty datasets.
func TestCollectionsTrimAndEmptyData(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	err := r.Collections("ok",
		Collection{Name: "  rows  ", Info: map[string]int{"total": 0}, Data: []testRecord{}},
		Collection{Name: "other", Data: []testRecord{{ID: 2}}},
	)
	if err != nil {
		t.Fatalf("collections call failed: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	var cols []map[string]json.RawMessage
	if err := json.Unmarshal(raw["collections"], &cols); err != nil {
		t.Fatalf("collections is not an array: %v", err)
	}
	if len(cols) != 2 {
		t.Fatalf("collections length = %d, want 2", len(cols))
	}
	var firstName string
	if err := json.Unmarshal(cols[0]["name"], &firstName); err != nil || firstName != "rows" {
		t.Fatalf("name not trimmed: %q (%v)", firstName, err)
	}
	var emptyData []testRecord
	if err := json.Unmarshal(cols[0]["data"], &emptyData); err != nil {
		t.Fatalf("empty data not emitted: %v", err)
	}
	if len(emptyData) != 0 {
		t.Fatalf("empty data = %v, want []", emptyData)
	}
}

// TestCollectionsRespectsStatus verifies the helper honors WithStatus.
func TestCollectionsRespectsStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec).WithStatus(http.StatusCreated)
	if err := r.Collections("ok",
		Collection{Name: "rows", Data: []testRecord{{ID: 1}}},
		Collection{Name: "other", Data: []testRecord{{ID: 2}}},
	); err != nil {
		t.Fatalf("collections call failed: %v", err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
}

// TestCollectionsXML ensures collections appear in XML output.
func TestCollectionsXML(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t", ContentType: ContentTypeXML}).WithWriter(rec)
	err := r.Collections("ok",
		Collection{Name: "rows", Info: map[string]int{"total": 1}, Data: []testRecord{{ID: 1, Name: "a"}}},
		Collection{Name: "other", Data: []testRecord{{ID: 2, Name: "b"}}},
	)
	if err != nil {
		t.Fatalf("collections call failed: %v", err)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "<collections>") ||
		!strings.Contains(out, "<name>rows</name>") ||
		!strings.Contains(out, "<info><total>1</total></info>") ||
		!strings.Contains(out, "<data><ID>1</ID>") {
		t.Fatalf("collections missing from XML: %s", out)
	}
}

// TestCollectionsAndDataExclusive verifies top-level data and collections
// cannot be mixed.
func TestCollectionsAndDataExclusive(t *testing.T) {
	cols := []Collection{
		{Name: "people", Data: []testRecord{{ID: 1}}},
		{Name: "tables", Data: []testRecord{{ID: 2}}},
	}
	for _, collections := range [][]Collection{cols, cols[:1]} {
		rec := httptest.NewRecorder()
		r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
		err := r.Push(rec, Response{
			Status:      StatusSuccessful,
			Data:        map[string]string{"game": "whot"},
			Collections: collections,
		})
		if !errors.Is(err, ErrInvalidCollection) {
			t.Fatalf("error = %v, want ErrInvalidCollection", err)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("mixed data/collections wrote a body: %s", rec.Body.String())
		}
	}
}

// TestPushCollectionsValid verifies direct Response use gets the same
// normalization and allows a top-level shared info.
func TestPushCollectionsValid(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	cols := []Collection{
		{Name: " people ", Info: map[string]int{"total": 20}, Data: []testRecord{{ID: 1}}},
		{Name: "tables", Info: map[string]int{"total": 5}, Data: []testRecord{{ID: 2}}},
	}
	err := r.Push(rec, Response{
		Status:      StatusSuccessful,
		Info:        map[string]string{"game": "whot"},
		Collections: cols,
	})
	if err != nil {
		t.Fatalf("push failed: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["data"]; ok {
		t.Fatalf("collections unexpectedly wrote data: %s", rec.Body.String())
	}
	var gotCols []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw["collections"], &gotCols); err != nil {
		t.Fatalf("collections is not an array: %v", err)
	}
	if len(gotCols) != 2 || gotCols[0].Name != "people" {
		t.Fatalf("collections names not normalized: %+v", gotCols)
	}
}

// TestPushSingleCollection verifies direct Push also relaxes one collection to
// the top-level single-group shape.
func TestPushSingleCollection(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	err := r.Push(rec, Response{
		Status: StatusSuccessful,
		Collections: []Collection{{
			Name: "rows",
			Info: map[string]int{"total": 1},
			Data: []testRecord{{ID: 1}},
		}},
	})
	if err != nil {
		t.Fatalf("push failed: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["collections"]; ok {
		t.Fatalf("single collection wrote collections: %s", rec.Body.String())
	}
	if _, ok := raw["data"]; !ok {
		t.Fatalf("single collection missing data: %s", rec.Body.String())
	}
}

// TestCollectionsWithInfoMisbind rejects a Collection passed as info.
func TestCollectionsWithInfoMisbind(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	err := r.CollectionsWithInfo("ok",
		Collection{Name: "one", Data: []testRecord{{ID: 1}}},
		Collection{Name: "two", Data: []testRecord{{ID: 2}}},
	)
	if !errors.Is(err, ErrInvalidCollection) {
		t.Fatalf("error = %v, want ErrInvalidCollection", err)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("misbound info wrote a body: %s", rec.Body.String())
	}
}

// TestDataRemainsComposite locks in the distinction between a composite Data
// payload and multiple Collections.
func TestDataRemainsComposite(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	payload := map[string]interface{}{
		"game":      "arcade",
		"people":    []testRecord{{ID: 1, Name: "a"}},
		"following": []testRecord{{ID: 2, Name: "b"}},
	}
	if err := r.Data("online", payload); err != nil {
		t.Fatalf("data call failed: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["collections"]; ok {
		t.Fatalf("composite data unexpectedly wrote collections: %s", rec.Body.String())
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw["data"], &data); err != nil {
		t.Fatalf("data is not an object: %v", err)
	}
	if _, ok := data["people"]; !ok {
		t.Fatalf("people missing from composite data: %s", raw["data"])
	}
	if _, ok := data["following"]; !ok {
		t.Fatalf("following missing from composite data: %s", raw["data"])
	}
}

// TestResponseSingleInfoData locks the single-group Response shape.
func TestResponseSingleInfoData(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	if err := r.Response("ok", map[string]int{"total": 1}, []testRecord{{ID: 1}}); err != nil {
		t.Fatalf("response call failed: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["info"]; !ok {
		t.Fatalf("missing top-level info: %s", rec.Body.String())
	}
	if _, ok := raw["data"]; !ok {
		t.Fatalf("missing top-level data: %s", rec.Body.String())
	}
	if _, ok := raw["collections"]; ok {
		t.Fatalf("Response unexpectedly wrote collections: %s", rec.Body.String())
	}
}

// TestResponseNilInfo verifies nil info is omitted, not encoded as null.
func TestResponseNilInfo(t *testing.T) {
	rec := httptest.NewRecorder()
	r := NewRenderer(Setting{Name: "t"}).WithWriter(rec)
	if err := r.Response("ok", nil, []testRecord{{ID: 1}}); err != nil {
		t.Fatalf("response call failed: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := raw["info"]; ok {
		t.Fatalf("nil info was not omitted: %s", rec.Body.String())
	}
	if _, ok := raw["data"]; !ok {
		t.Fatalf("missing data: %s", rec.Body.String())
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
