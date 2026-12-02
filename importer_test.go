package importapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const crlf = "\r\n"

func header(names ...string) string { return strings.Join(names, ",") }

func csv(rows ...string) string { return strings.Join(rows, crlf) + crlf }

// apiCode extracts the "code" of a non-report error response.
func apiCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return e.Code
}

func TestCSVParserBasics(t *testing.T) {
	// BOM, quoted comma, escaped quote, preserved spaces.
	body := "\xEF\xBB\xBFa,b,c" + crlf + "\"x, y\",\"say \"\"hi\"\"\", z " + crlf
	recs, err := parseCSV([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("got %d records", len(recs))
	}
	if recs[0].fields[0] != "a" {
		t.Fatalf("BOM leaked into first column name: %q", recs[0].fields[0])
	}
	want := []string{"x, y", `say "hi"`, " z "}
	for i := range want {
		if recs[1].fields[i] != want[i] {
			t.Fatalf("field %d = %q, want %q", i, recs[1].fields[i], want[i])
		}
	}
	if recs[1].line != 2 {
		t.Fatalf("record line = %d, want 2", recs[1].line)
	}
}

func TestCSVParserEmbeddedNewlineLineNumbers(t *testing.T) {
	body := csv("h", "a,\"one"+crlf+"two\"", "", "b")
	recs, err := parseCSV([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	// header=1, record at 2 ends on 3, blank line 4, record b at 5.
	if got := []int{recs[0].line, recs[1].line, recs[2].line}; got[0] != 1 || got[1] != 2 || got[2] != 5 {
		t.Fatalf("lines = %v, want [1 2 5]", got)
	}
	if recs[1].fields[1] != "one\r\ntwo" {
		t.Fatalf("embedded newline preserved as %q", recs[1].fields[1])
	}
}

func TestMalformedCSV(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)
	body := header("member_no", "phone", "level", "joined_on") + crlf +
		"M10001,13800138000,gold,\"2024-01-01" + crlf // unterminated quote
	rec := do(t, h, "/imports?batch=X", body)
	if rec.Code != http.StatusBadRequest || apiCode(t, rec) != "malformed_csv" {
		t.Fatalf("status=%d code=%s, want 400 malformed_csv", rec.Code, apiCode(t, rec))
	}
	if store.Len() != 0 {
		t.Fatal("malformed input wrote records")
	}
}

func TestMissingColumnsSorted(t *testing.T) {
	h := newHandler(NewMemoryStore())
	body := csv("phone,extra", "13800138000,x")
	rec := do(t, h, "/imports?batch=X", body)
	if rec.Code != http.StatusBadRequest || apiCode(t, rec) != "missing_column" {
		t.Fatalf("status=%d code=%s", rec.Code, apiCode(t, rec))
	}
	var e struct {
		Columns []string `json:"columns"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	want := []string{"joined_on", "level", "member_no"}
	if strings.Join(e.Columns, ",") != strings.Join(want, ",") {
		t.Fatalf("columns = %v, want %v", e.Columns, want)
	}
}

func TestDuplicateColumn(t *testing.T) {
	h := newHandler(NewMemoryStore())
	body := csv("member_no,phone,level,joined_on,member_no", "M10001,13800138000,gold,2024-01-01,M10001")
	rec := do(t, h, "/imports?batch=X", body)
	if rec.Code != http.StatusBadRequest || apiCode(t, rec) != "duplicate_column" {
		t.Fatalf("status=%d code=%s, want 400 duplicate_column", rec.Code, apiCode(t, rec))
	}
}

func TestHeaderCaseSensitiveAndExtraColumnsIgnored(t *testing.T) {
	h := newHandler(NewMemoryStore())
	// Wrong case for member_no means it is missing.
	rec := do(t, h, "/imports?batch=X", csv("Member_No,phone,level,joined_on", "M10001,13800138000,gold,2024-01-01"))
	if rec.Code != http.StatusBadRequest || apiCode(t, rec) != "missing_column" {
		t.Fatalf("case sensitivity: status=%d code=%s", rec.Code, apiCode(t, rec))
	}

	// Extra columns are ignored, name is optional.
	rec = do(t, h, "/imports?batch=Y", csv(
		"member_no,phone,level,joined_on,extra",
		"M10001,13800138000,gold,2024-02-29,whatever",
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("extra column status=%d body=%s", rec.Code, rec.Body)
	}
}

func TestFieldValidationOrderAndOneErrorPerField(t *testing.T) {
	h := newHandler(NewMemoryStore())
	longName := strings.Repeat("a", 21)
	body := csv(
		"member_no,phone,level,joined_on,name",
		"bad!,1380013800,vip,2026-02-30,"+longName,
	)
	rec := do(t, h, "/imports?batch=X", body)
	d := decode(t, rec)
	expectErrors(t, d.Errors, []errorEntry{
		{Line: 2, Field: "member_no", Code: "invalid_format"},
		{Line: 2, Field: "phone", Code: "invalid_format"},
		{Line: 2, Field: "level", Code: "invalid_value"},
		{Line: 2, Field: "joined_on", Code: "invalid_date"},
		{Line: 2, Field: "name", Code: "invalid_length"},
	})
}

func TestNameLengthBoundaries(t *testing.T) {
	h := newHandler(NewMemoryStore())
	name20 := strings.Repeat("a", 20)
	name21 := strings.Repeat("a", 21)
	rec := do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on,name",
		"M10001,13800138000,gold,2024-01-01,"+name20,
		"M10002,13800138000,gold,2024-01-01,"+name21,
		"M10003,13800138000,gold,2024-01-01,",
	))
	d := decode(t, rec)
	if d.Imported != 2 || d.Rejected != 1 {
		t.Fatalf("counts imported=%d rejected=%d", d.Imported, d.Rejected)
	}
	expectErrors(t, d.Errors, []errorEntry{{Line: 3, Field: "name", Code: "invalid_length"}})
}

func TestJoinedOnTodayAndFuture(t *testing.T) {
	h := newHandler(NewMemoryStore())
	rec := do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on",
		"M10001,13800138000,gold,2026-12-01", // today: ok
		"M10002,13800138000,gold,2026-12-02", // tomorrow: in_future
	))
	d := decode(t, rec)
	if d.Imported != 1 || d.Rejected != 1 {
		t.Fatalf("counts imported=%d rejected=%d", d.Imported, d.Rejected)
	}
	expectErrors(t, d.Errors, []errorEntry{{Line: 3, Field: "joined_on", Code: "in_future"}})
}

func TestColumnCountIsOnlyError(t *testing.T) {
	h := newHandler(NewMemoryStore())
	// Row has a malformed member_no and wrong field count: only column_count.
	rec := do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on,name",
		"bad,13600136000,silver,2026-12-01",
	))
	d := decode(t, rec)
	expectErrors(t, d.Errors, []errorEntry{{Line: 2, Field: "row", Code: "column_count"}})
}

func TestDuplicatePriority(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)

	// The earlier M10001 row is invalid (bad phone); the later identical
	// member_no is still duplicate_in_batch, not invalid_format.
	rec := do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on",
		"M10001,1380013800,gold,2024-01-01",
		"M10001,13800138000,gold,2024-01-01",
		"M10001,13800138000,gold,2024-01-01",
	))
	d := decode(t, rec)
	expectErrors(t, d.Errors, []errorEntry{
		{Line: 2, Field: "phone", Code: "invalid_format"},
		{Line: 3, Field: "member_no", Code: "duplicate_in_batch"},
		{Line: 4, Field: "member_no", Code: "duplicate_in_batch"},
	})

	// A format error outranks duplicate_in_batch even when the value repeats.
	store2 := NewMemoryStore()
	h2 := newHandler(store2)
	rec = do(t, h2, "/imports?batch=Y", csv(
		"member_no,phone,level,joined_on",
		"ab,13800138000,gold,2024-01-01",
		"ab,13800138000,gold,2024-01-01",
	))
	d = decode(t, rec)
	expectErrors(t, d.Errors, []errorEntry{
		{Line: 2, Field: "member_no", Code: "invalid_format"},
		{Line: 3, Field: "member_no", Code: "invalid_format"},
	})
}

func TestUnchangedAndConflict(t *testing.T) {
	store := NewMemoryStore()
	store.Put(Member{"M10001", "13800138000", "gold", "2024-01-01", "Li"})
	store.Put(Member{"M10002", "13900139000", "silver", "2024-01-01", "Wang"})
	h := newHandler(store)
	before := store.Puts()

	rec := do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on,name",
		"M10001,13800138000,gold,2024-01-01,Li",    // unchanged
		"M10002,13900139000,basic,2024-01-01,Wang", // conflict (level differs)
		"M10003,13700137000,gold,2024-01-01,Sun",   // new
	))
	d := decode(t, rec)
	if d.Total != 3 || d.Imported != 1 || d.Unchanged != 1 || d.Rejected != 1 {
		t.Fatalf("counts total=%d imported=%d unchanged=%d rejected=%d",
			d.Total, d.Imported, d.Unchanged, d.Rejected)
	}
	expectErrors(t, d.Errors, []errorEntry{{Line: 3, Field: "member_no", Code: "conflict"}})
	if got := store.Puts() - before; got != 1 {
		t.Fatalf("writes = %d, want only the new row", got)
	}
	if m, _ := store.Get("M10002"); m.Level != "silver" {
		t.Fatalf("conflicting row overwrote storage: %+v", m)
	}
}

func TestConflictReportedAlongsideFieldError(t *testing.T) {
	store := NewMemoryStore()
	store.Put(Member{"M10001", "13800138000", "gold", "2024-01-01", "Li"})
	h := newHandler(store)
	// Wrong phone (invalid) and different content from storage (conflict).
	d := decode(t, do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on,name",
		"M10001,1380013800,gold,2024-01-01,Li",
	)))
	expectErrors(t, d.Errors, []errorEntry{
		{Line: 2, Field: "member_no", Code: "conflict"},
		{Line: 2, Field: "phone", Code: "invalid_format"},
	})
}

func TestDuplicateBeatsConflict(t *testing.T) {
	store := NewMemoryStore()
	store.Put(Member{"M10001", "13800138000", "gold", "2024-01-01", "Li"})
	h := newHandler(store)
	rec := do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on,name",
		"M10001,13800138000,gold,2024-01-01,Other", // would conflict
		"M10001,13800138000,gold,2024-01-01,Other", // duplicate outranks conflict
	))
	d := decode(t, rec)
	expectErrors(t, d.Errors, []errorEntry{
		{Line: 2, Field: "member_no", Code: "conflict"},
		{Line: 3, Field: "member_no", Code: "duplicate_in_batch"},
	})
}

func TestRecordLimit(t *testing.T) {
	makeRows := func(n int) string {
		var b strings.Builder
		b.WriteString("member_no,phone,level,joined_on,name" + crlf)
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "M%05d,13800138000,basic,2026-12-01,", i)
			b.WriteString(crlf)
		}
		return b.String()
	}

	h := newHandler(NewMemoryStore())
	if rec := do(t, h, "/imports?batch=A", makeRows(1000)); rec.Code != http.StatusOK {
		t.Fatalf("1000 rows: status=%d body=%s", rec.Code, rec.Body)
	}

	store := NewMemoryStore()
	h2 := newHandler(store)
	rec := do(t, h2, "/imports?batch=B", makeRows(1001))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("1001 rows: status=%d, want 413", rec.Code)
	}
	if store.Len() != 0 {
		t.Fatal("over-limit batch wrote records")
	}
}

func TestBlankLinesNotRecords(t *testing.T) {
	h := newHandler(NewMemoryStore())
	body := "member_no,phone,level,joined_on" + crlf + crlf + "   " + crlf +
		"M10001,13800138000,gold,2024-01-01" + crlf + crlf
	d := decode(t, do(t, h, "/imports?batch=X", body))
	if d.Total != 1 || d.Imported != 1 {
		t.Fatalf("total=%d imported=%d, want 1/1", d.Total, d.Imported)
	}
}

func TestQueryParameterValidation(t *testing.T) {
	h := newHandler(NewMemoryStore())
	valid := csv("member_no,phone,level,joined_on", "M10001,13800138000,gold,2024-01-01")

	if rec := do(t, h, "/imports", valid); rec.Code != http.StatusBadRequest || apiCode(t, rec) != "missing_batch" {
		t.Fatalf("missing batch: status=%d code=%s", rec.Code, apiCode(t, rec))
	}
	if rec := do(t, h, "/imports?batch=X&mode=bogus", valid); rec.Code != http.StatusBadRequest || apiCode(t, rec) != "invalid_mode" {
		t.Fatalf("bad mode: status=%d code=%s", rec.Code, apiCode(t, rec))
	}
	// Default mode is lenient.
	if d := decode(t, do(t, h, "/imports?batch=X", valid)); d.Mode != "lenient" {
		t.Fatalf("default mode = %q", d.Mode)
	}

	req := httptest.NewRequest(http.MethodGet, "/imports?batch=X", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rec.Code)
	}
}

func TestBatchIdempotency(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)
	body := csv("member_no,phone,level,joined_on", "M10001,13800138000,gold,2024-01-01")

	first := do(t, h, "/imports?batch=B", body)
	putsAfterFirst := store.Puts()
	second := do(t, h, "/imports?batch=B", body)

	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("statuses %d %d", first.Code, second.Code)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("replay body differs")
	}
	if store.Puts() != putsAfterFirst {
		t.Fatalf("replay wrote again: %d -> %d", putsAfterFirst, store.Puts())
	}

	if rec := do(t, h, "/imports?batch=B", body+csv("M10002,13800138000,gold,2024-01-01")[len(csv("member_no,phone,level,joined_on")):]); rec.Code != http.StatusConflict || apiCode(t, rec) != "batch_conflict" {
		t.Fatalf("changed body: status=%d code=%s", rec.Code, apiCode(t, rec))
	}
	if rec := do(t, h, "/imports?batch=B&mode=strict", body); rec.Code != http.StatusConflict || apiCode(t, rec) != "batch_conflict" {
		t.Fatalf("changed mode: status=%d code=%s", rec.Code, apiCode(t, rec))
	}
}

func TestWriteFailureRollsBackAndForgetsBatch(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)
	body := csv(
		"member_no,phone,level,joined_on",
		"M10001,13800138000,gold,2024-01-01",
		"M10002,13800138000,gold,2024-01-01",
		"M10003,13800138000,gold,2024-01-01",
	)

	store.FailNthWrite(2)
	rec := do(t, h, "/imports?batch=R", body)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d, want 500; body %s", rec.Code, rec.Body)
	}
	if store.Len() != 0 {
		t.Fatalf("partial batch left %d records: %+v", store.Len(), store.All())
	}

	// Failure is one-shot. The same batch is treated as brand new.
	rec = do(t, h, "/imports?batch=R", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry status=%d, want 200; body %s", rec.Code, rec.Body)
	}
	d := decode(t, rec)
	if d.Imported != 3 {
		t.Fatalf("retry imported=%d, want 3", d.Imported)
	}
	if store.Len() != 3 {
		t.Fatalf("retry stored %d records", store.Len())
	}
}

func TestWriteFailureLeavesPreexistingRecordsIntact(t *testing.T) {
	store := NewMemoryStore()
	store.Put(Member{"M10001", "13800138000", "gold", "2024-01-01", "Old"})
	h := newHandler(store)

	// The first row is unchanged (skipped, not written); the second and third
	// are inserts, and the second insert fails.
	store.FailNthWrite(2)
	body := csv(
		"member_no,phone,level,joined_on,name",
		"M10001,13800138000,gold,2024-01-01,Old",
		"M10002,13800138000,gold,2024-01-01,New",
		"M10003,13800138000,gold,2024-01-01,New",
	)
	if rec := do(t, h, "/imports?batch=R", body); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d", rec.Code)
	}
	if m, ok := store.Get("M10001"); !ok || m.Name != "Old" {
		t.Fatalf("preexisting record disturbed: %+v %v", m, ok)
	}
	if store.Len() != 1 {
		t.Fatalf("inserts not rolled back: %+v", store.All())
	}
}

func TestConcurrentDuplicateSubmissions(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)
	body := csv(
		"member_no,phone,level,joined_on",
		"M10001,13800138000,gold,2024-01-01",
		"M10002,13800138000,gold,2024-01-01",
	)

	const n = 8
	bodies := make([]string, n)
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/imports?batch=C", strings.NewReader(body))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			bodies[i] = rec.Body.String()
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		if codes[i] != http.StatusOK {
			t.Fatalf("request %d status=%d", i, codes[i])
		}
		if bodies[i] != bodies[0] {
			t.Fatalf("request %d body differs:\n%s\n%s", i, bodies[i], bodies[0])
		}
	}
	if store.Puts() != 2 {
		t.Fatalf("store wrote %d times, want 2", store.Puts())
	}
}

func TestStrictAllValidWrites(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)
	rec := do(t, h, "/imports?batch=S&mode=strict", csv(
		"member_no,phone,level,joined_on",
		"M10001,13800138000,gold,2024-01-01",
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	if store.Len() != 1 {
		t.Fatalf("strict wrote %d records", store.Len())
	}
}

// plainStore is a MemberStore + DeleteStore without transactions, exercising
// the importer's journal-based rollback path.
type plainStore struct {
	mu      sync.Mutex
	members map[string]Member
	puts    int
	failAt  int
}

func newPlainStore() *plainStore { return &plainStore{members: map[string]Member{}} }

func (s *plainStore) Get(no string) (Member, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.members[no]
	return m, ok
}

func (s *plainStore) Put(m Member) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	if s.failAt != 0 && s.puts == s.failAt {
		s.failAt = 0
		return ErrWriteFailed
	}
	s.members[m.MemberNo] = m
	return nil
}

func (s *plainStore) Delete(no string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.members, no)
	return nil
}

func TestJournalRollbackWithoutTransactions(t *testing.T) {
	store := newPlainStore()
	store.members["M10001"] = Member{"M10001", "13800138000", "gold", "2024-01-01", "Old"}
	h := newHandler(store)

	store.failAt = 2 // first insert ok, second insert fails
	body := csv(
		"member_no,phone,level,joined_on,name",
		"M10001,13800138000,gold,2024-01-01,Old", // unchanged, not written
		"M10002,13800138000,gold,2024-01-01,New", // written
		"M10003,13800138000,gold,2024-01-01,New", // fails
	)
	if rec := do(t, h, "/imports?batch=R", body); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d", rec.Code)
	}
	if m := store.members["M10001"]; m.Name != "Old" {
		t.Fatalf("preexisting record disturbed: %+v", m)
	}
	if len(store.members) != 1 {
		t.Fatalf("inserts not removed: %+v", store.members)
	}
}

func TestTimeFromInjectedClock(t *testing.T) {
	// A different "today" changes whether 2026-12-02 is in the future.
	h := NewImporter(NewMemoryStore(), func() time.Time {
		return time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	})
	d := decode(t, do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on",
		"M10001,13800138000,gold,2026-12-02",
	)))
	if d.Imported != 1 {
		t.Fatalf("imported=%d, want 1 with clock at 2026-12-03", d.Imported)
	}
}
