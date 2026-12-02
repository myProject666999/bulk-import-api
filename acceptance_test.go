package importapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// today is the clock the acceptance scenario uses: 2026-12-01.
func fixedClock() time.Time {
	return time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
}

// acceptanceCSV builds the six-record acceptance file. It is CRLF throughout
// and starts with a UTF-8 BOM, exactly like the file described in the brief:
//
//	line 1  header
//	line 2  M10001 ... "Li, Wei"
//	line 3  M10002 with a 10-digit phone and 2026-02-30
//	line 4  blank
//	line 5  M10003 with vip and a name containing a CRLF (record spans 5-6)
//	line 7  M10001 repeated
//	line 8  four fields only
//	line 9  M10006
func acceptanceCSV() string {
	var b strings.Builder
	b.WriteString("\xEF\xBB\xBF")
	rows := []string{
		"member_no,phone,level,joined_on,name",
		"M10001,13800138000,gold,2024-02-29,\"Li, Wei\"",
		"M10002,1380013800,basic,2026-02-30,Zhao",
		"",
		"M10003,13900139000,vip,2026-12-02,\"Wang\r\nXiao\"",
		"M10001,13700137000,silver,2025-01-01,Dup",
		"m1,13600136000,silver,2026-12-01",
		"M10006,13500135000,basic,2026-12-01,Sun",
	}
	b.WriteString(strings.Join(rows, "\r\n"))
	b.WriteString("\r\n")
	return b.String()
}

// correctedCSV is the follow-up file: M10001 unchanged, M10006 with a new
// name, and M10002/M10003 fixed.
func correctedCSV() string {
	var b strings.Builder
	b.WriteString("\xEF\xBB\xBF")
	rows := []string{
		"member_no,phone,level,joined_on,name",
		"M10001,13800138000,gold,2024-02-29,\"Li, Wei\"",
		"M10006,13500135000,basic,2026-12-01,Sun Li",
		"M10002,13800138001,basic,2026-02-28,Zhao",
		"M10003,13900139000,gold,2026-11-30,\"Wang\r\nXiao\"",
	}
	b.WriteString(strings.Join(rows, "\r\n"))
	b.WriteString("\r\n")
	return b.String()
}

func newHandler(store MemberStore) *Importer {
	return NewImporter(store, fixedClock)
}

// do sends one request through the handler and returns the recorder.
func do(t *testing.T, h http.Handler, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type decoded struct {
	Batch     string
	Mode      string
	Total     int
	Imported  int
	Unchanged int
	Rejected  int
	Errors    []struct {
		Line  int    `json:"line"`
		Field string `json:"field"`
		Code  string `json:"code"`
	}
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) decoded {
	t.Helper()
	var d decoded
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return d
}

func expectErrors(t *testing.T, got []struct {
	Line  int    `json:"line"`
	Field string `json:"field"`
	Code  string `json:"code"`
}, want []errorEntry) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d errors, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Line != want[i].Line || got[i].Field != want[i].Field || got[i].Code != want[i].Code {
			t.Fatalf("error %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestAcceptanceLenient(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)

	rec := do(t, h, "/imports?batch=B1", acceptanceCSV())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
	}
	d := decode(t, rec)
	if d.Batch != "B1" || d.Mode != "lenient" {
		t.Fatalf("batch/mode = %q/%q", d.Batch, d.Mode)
	}
	if d.Total != 6 || d.Imported != 2 || d.Unchanged != 0 || d.Rejected != 4 {
		t.Fatalf("counts total=%d imported=%d unchanged=%d rejected=%d, want 6/2/0/4",
			d.Total, d.Imported, d.Unchanged, d.Rejected)
	}
	if d.Imported+d.Unchanged+d.Rejected != d.Total {
		t.Fatalf("counts do not sum to total")
	}
	expectErrors(t, d.Errors, []errorEntry{
		{Line: 3, Field: "phone", Code: "invalid_format"},
		{Line: 3, Field: "joined_on", Code: "invalid_date"},
		{Line: 5, Field: "level", Code: "invalid_value"},
		{Line: 5, Field: "joined_on", Code: "in_future"},
		{Line: 7, Field: "member_no", Code: "duplicate_in_batch"},
		{Line: 8, Field: "row", Code: "column_count"},
	})

	// The two valid rows are stored, in file order.
	all := store.All()
	if len(all) != 2 {
		t.Fatalf("store has %d records, want 2: %+v", len(all), all)
	}
	if m := all["M10001"]; m != (Member{"M10001", "13800138000", "gold", "2024-02-29", "Li, Wei"}) {
		t.Fatalf("M10001 = %+v", m)
	}
	if m := all["M10006"]; m != (Member{"M10006", "13500135000", "basic", "2026-12-01", "Sun"}) {
		t.Fatalf("M10006 = %+v", m)
	}
}

func TestAcceptanceStrictFreshStore(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)

	rec := do(t, h, "/imports?batch=S1&mode=strict", acceptanceCSV())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body %s", rec.Code, rec.Body)
	}
	d := decode(t, rec)
	if d.Total != 6 || d.Imported != 0 || d.Rejected != 4 {
		t.Fatalf("counts total=%d imported=%d unchanged=%d rejected=%d", d.Total, d.Imported, d.Unchanged, d.Rejected)
	}
	if d.Imported+d.Unchanged+d.Rejected != d.Total {
		t.Fatalf("counts do not sum to total")
	}
	if store.Len() != 0 {
		t.Fatalf("store not empty after strict rejection: %+v", store.All())
	}
	expectErrors(t, d.Errors, []errorEntry{
		{Line: 3, Field: "phone", Code: "invalid_format"},
		{Line: 3, Field: "joined_on", Code: "invalid_date"},
		{Line: 5, Field: "level", Code: "invalid_value"},
		{Line: 5, Field: "joined_on", Code: "in_future"},
		{Line: 7, Field: "member_no", Code: "duplicate_in_batch"},
		{Line: 8, Field: "row", Code: "column_count"},
	})

	// The strict rejection is remembered: a byte-identical replay gets the
	// same 422 without touching the store.
	again := do(t, h, "/imports?batch=S1&mode=strict", acceptanceCSV())
	if again.Code != http.StatusUnprocessableEntity {
		t.Fatalf("replay status = %d, want 422", again.Code)
	}
	if again.Body.String() != rec.Body.String() {
		t.Fatalf("replay body differs:\n%s\n%s", again.Body, rec.Body)
	}
}

func TestAcceptanceCorrectedFile(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)

	// First, the original file in lenient mode populates M10001 and M10006.
	if rec := do(t, h, "/imports?batch=B1", acceptanceCSV()); rec.Code != http.StatusOK {
		t.Fatalf("first import status = %d: %s", rec.Code, rec.Body)
	}

	// Corrected file under a new batch. mode is omitted, so default lenient.
	rec := do(t, h, "/imports?batch=B2", correctedCSV())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
	}
	d := decode(t, rec)
	if d.Batch != "B2" || d.Mode != "lenient" {
		t.Fatalf("batch/mode = %q/%q", d.Batch, d.Mode)
	}
	if d.Total != 4 || d.Imported != 2 || d.Unchanged != 1 || d.Rejected != 1 {
		t.Fatalf("counts total=%d imported=%d unchanged=%d rejected=%d, want 4/2/1/1",
			d.Total, d.Imported, d.Unchanged, d.Rejected)
	}
	expectErrors(t, d.Errors, []errorEntry{
		{Line: 3, Field: "member_no", Code: "conflict"},
	})

	all := store.All()
	if len(all) != 4 {
		t.Fatalf("store has %d records, want 4", len(all))
	}
	if m := all["M10006"]; m.Name != "Sun" {
		t.Fatalf("M10006 was overwritten by the conflicting row: %+v", m)
	}
	if m := all["M10002"]; m.JoinedOn != "2026-02-28" {
		t.Fatalf("M10002 = %+v", m)
	}
}
