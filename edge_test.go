package importapi

import (
	"strings"
	"testing"
)

// TestBareCRLineEndings covers files whose records end with a lone CR.
func TestBareCRLineEndings(t *testing.T) {
	body := strings.Join([]string{
		"member_no,phone,level,joined_on",
		"M10001,13800138000,gold,2024-01-01",
		"M10002,13800138000,gold,2024-01-01",
	}, "\r") + "\r"
	recs, err := parseCSV([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("got %d records, want 3", len(recs))
	}
	if recs[1].line != 2 || recs[2].line != 3 {
		t.Fatalf("lines = %d,%d", recs[1].line, recs[2].line)
	}
}

// TestExtraNameColumnWhitespace verifies a name holding only spaces is kept
// verbatim rather than trimmed.
func TestNameWhitespacePreserved(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)
	d := decode(t, do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on,name",
		"M10001,13800138000,gold,2024-01-01,  padded  ",
	)))
	if d.Imported != 1 {
		t.Fatalf("imported=%d", d.Imported)
	}
	if m, _ := store.Get("M10001"); m.Name != "  padded  " {
		t.Fatalf("name = %q", m.Name)
	}
}

// TestSpacedMemberNoIsInvalid documents that a padded member_no is a format
// error because fields are never trimmed.
func TestSpacedMemberNoIsInvalid(t *testing.T) {
	h := newHandler(NewMemoryStore())
	d := decode(t, do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on",
		" M10001,13800138000,gold,2024-01-01",
	)))
	expectErrors(t, d.Errors, []errorEntry{{Line: 2, Field: "member_no", Code: "invalid_format"}})
}

// TestNoNameColumn makes sure a header without name validates rows normally.
func TestNoNameColumn(t *testing.T) {
	store := NewMemoryStore()
	h := newHandler(store)
	d := decode(t, do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on",
		"M10001,13800138000,gold,2024-01-01",
	)))
	if d.Imported != 1 {
		t.Fatalf("imported=%d", d.Imported)
	}
	if m, _ := store.Get("M10001"); m.Name != "" {
		t.Fatalf("name = %q, want empty", m.Name)
	}
}

// TestEmptyBodyIsMissingColumn covers a body with no header at all.
func TestEmptyBodyIsMissingColumn(t *testing.T) {
	h := newHandler(NewMemoryStore())
	rec := do(t, h, "/imports?batch=X", "")
	if rec.Code != 400 || apiCode(t, rec) != "missing_column" {
		t.Fatalf("status=%d code=%s", rec.Code, apiCode(t, rec))
	}
}

// TestUnchangedIgnoresMissingNameColumn confirms name defaults to "" when the
// column is absent, so comparing against a stored empty name is unchanged.
func TestUnchangedMissingNameColumn(t *testing.T) {
	store := NewMemoryStore()
	store.Put(Member{"M10001", "13800138000", "gold", "2024-01-01", ""})
	h := newHandler(store)
	d := decode(t, do(t, h, "/imports?batch=X", csv(
		"member_no,phone,level,joined_on",
		"M10001,13800138000,gold,2024-01-01",
	)))
	if d.Unchanged != 1 || d.Imported != 0 {
		t.Fatalf("unchanged=%d imported=%d", d.Unchanged, d.Imported)
	}
}
