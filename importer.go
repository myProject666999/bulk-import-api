package importapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Member is one membership record as stored.
type Member struct {
	MemberNo string
	Phone    string
	Level    string
	JoinedOn string // validated yyyy-mm-dd calendar date
	Name     string
}

// MemberStore is the persistence boundary from the brief: read one record by
// member_no and write one record.
type MemberStore interface {
	Get(memberNo string) (Member, bool)
	Put(m Member) error
}

// TransactionalStore is an optional capability. When the store supports it the
// importer wraps a batch in Begin/Commit and undoes a failed batch with
// Rollback, which also removes records inserted earlier in that batch.
type TransactionalStore interface {
	MemberStore
	Begin() error
	Commit() error
	Rollback() error
}

// DeleteStore is an optional capability that lets the importer undo an insert
// when the store offers neither transactions nor a rollback hook. Combined
// with Get/Put it is enough to restore the pre-batch state exactly.
type DeleteStore interface {
	MemberStore
	Delete(memberNo string) error
}

const (
	maxRecords = 1000
	maxBody    = 8 << 20
)

// requiredColumns are the header columns a file must provide.
var requiredColumns = []string{"member_no", "phone", "level", "joined_on"}

// fieldOrder is the order findings for one row are reported in.
var fieldOrder = []string{"member_no", "phone", "level", "joined_on", "name"}

// Importer is the POST /imports handler.
type Importer struct {
	store MemberStore
	now   func() time.Time

	mu      sync.Mutex
	batches map[string]*batchState
}

// batchState remembers the first saved outcome for a batch so a repeated
// identical submission replays it without touching the store.
type batchState struct {
	fingerprint string // mode + body, byte for byte
	status      int
	report      Report
}

// NewImporter builds a handler. now supplies the current time and is called
// once per import; a nil clock falls back to time.Now.
func NewImporter(store MemberStore, now func() time.Time) *Importer {
	if now == nil {
		now = time.Now
	}
	return &Importer{store: store, now: now, batches: make(map[string]*batchState)}
}

// errorEntry is one finding in the report.
type errorEntry struct {
	Line  int    `json:"line"`
	Field string `json:"field"`
	Code  string `json:"code"`
}

// Report is the JSON body of a completed import (200 or 422).
type Report struct {
	Batch     string       `json:"batch"`
	Mode      string       `json:"mode"`
	Total     int          `json:"total"`
	Imported  int          `json:"imported"`
	Unchanged int          `json:"unchanged"`
	Rejected  int          `json:"rejected"`
	Errors    []errorEntry `json:"errors"`
}

// apiError is the JSON body of a rejected request (400, 409, 413, 500).
type apiError struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Columns []string `json:"columns,omitempty"`
}

// ServeHTTP implements POST /imports?batch=...&mode=lenient|strict.
func (im *Importer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, apiError{
			Code: "method_not_allowed", Message: "only POST is supported",
		})
		return
	}

	q := r.URL.Query()
	batch := q.Get("batch")
	if batch == "" {
		writeJSON(w, http.StatusBadRequest, apiError{
			Code: "missing_batch", Message: "query parameter batch is required",
		})
		return
	}
	mode := q.Get("mode")
	if mode == "" {
		mode = "lenient"
	}
	if mode != "lenient" && mode != "strict" {
		writeJSON(w, http.StatusBadRequest, apiError{
			Code: "invalid_mode", Message: "mode must be lenient or strict",
		})
		return
	}

	body, tooLarge, err := readBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{
			Code: "read_error", Message: "could not read request body",
		})
		return
	}
	if tooLarge {
		writeJSON(w, http.StatusRequestEntityTooLarge, apiError{
			Code: "payload_too_large", Message: "request body is too large",
		})
		return
	}

	status, report, apiErr, err := im.importBody(batch, mode, body)
	switch {
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, apiError{
			Code: "store_error", Message: "member store failed",
		})
	case apiErr != nil:
		writeJSON(w, status, *apiErr)
	default:
		writeJSON(w, status, report)
	}
}

func readBody(r *http.Request) (body []byte, tooLarge bool, err error) {
	defer r.Body.Close()
	body, err = io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > maxBody {
		return nil, true, nil
	}
	return body, false, nil
}

// importBody runs one batch. On success it returns the status and report; a
// request-level failure returns a status plus apiErr; err is reserved for a
// failure of the member store itself.
func (im *Importer) importBody(batch, mode string, body []byte) (int, Report, *apiError, error) {
	im.mu.Lock()
	defer im.mu.Unlock()

	fingerprint := mode + "\n" + string(body)
	if prev, ok := im.batches[batch]; ok {
		if prev.fingerprint != fingerprint {
			return http.StatusConflict, Report{}, &apiError{
				Code:    "batch_conflict",
				Message: "batch was already submitted with a different body or mode",
			}, nil
		}
		return prev.status, prev.report, nil, nil
	}

	status, report, apiErr, err := im.process(batch, mode, body)
	if err != nil || apiErr != nil {
		// 400/413/500 outcomes are not remembered: the batch can be retried
		// as if it were new.
		return status, report, apiErr, err
	}
	im.batches[batch] = &batchState{fingerprint: fingerprint, status: status, report: report}
	return status, report, nil, nil
}

func (im *Importer) process(batch, mode string, body []byte) (int, Report, *apiError, error) {
	records, err := parseCSV(body)
	if err != nil {
		return http.StatusBadRequest, Report{}, &apiError{
			Code: "malformed_csv", Message: "body is not valid CSV",
		}, nil
	}
	if len(records) == 0 {
		return http.StatusBadRequest, Report{}, &apiError{
			Code:    "missing_column",
			Message: "header is missing required columns",
			Columns: missingColumns(nil),
		}, nil
	}

	header := records[0]
	if dups := duplicateColumns(header.fields); len(dups) > 0 {
		return http.StatusBadRequest, Report{}, &apiError{
			Code:    "duplicate_column",
			Message: "header contains a duplicate column",
			Columns: dups,
		}, nil
	}
	idx := make(map[string]int, len(header.fields))
	for i, name := range header.fields {
		idx[name] = i
	}
	if missing := missingColumns(idx); len(missing) > 0 {
		return http.StatusBadRequest, Report{}, &apiError{
			Code:    "missing_column",
			Message: "header is missing required columns",
			Columns: missing,
		}, nil
	}

	rows := records[1:]
	if len(rows) > maxRecords {
		return http.StatusRequestEntityTooLarge, Report{}, &apiError{
			Code: "too_many_records", Message: "at most 1000 records are accepted",
		}, nil
	}

	now := im.now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	report := Report{
		Batch:  batch,
		Mode:   mode,
		Total:  len(rows),
		Errors: []errorEntry{},
	}

	seen := make(map[string]bool, len(rows))
	var toWrite []Member

	for _, rec := range rows {
		m, errs, class := im.classifyRow(rec, idx, len(header.fields), today, seen)
		switch class {
		case classImport:
			toWrite = append(toWrite, m)
			report.Imported++
		case classUnchanged:
			report.Unchanged++
		default: // classRejected
			report.Rejected++
			report.Errors = append(report.Errors, errs...)
		}
	}

	if mode == "strict" && report.Rejected > 0 {
		// Not a single row is written. Rows that would have been imported
		// are reported as unchanged so imported + unchanged + rejected ==
		// total still holds with imported at zero.
		report.Unchanged = report.Total - report.Rejected
		report.Imported = 0
		return http.StatusUnprocessableEntity, report, nil, nil
	}

	if len(toWrite) > 0 {
		if err := im.writeBatch(toWrite); err != nil {
			return http.StatusInternalServerError, Report{}, nil, err
		}
	}
	return http.StatusOK, report, nil, nil
}

// writeBatch writes members in order and undoes everything on failure.
func (im *Importer) writeBatch(members []Member) error {
	if tx, ok := im.store.(TransactionalStore); ok {
		if err := tx.Begin(); err != nil {
			return err
		}
		for _, m := range members {
			if err := im.store.Put(m); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			return err
		}
		return nil
	}

	// Fallback for a plain MemberStore: journal the prior state and replay it
	// in reverse. Overwritten records are restored; an inserted record is
	// removed only if the store also supports Delete.
	deleter, canDelete := im.store.(DeleteStore)
	type undo struct {
		memberNo string
		prev     Member
		existed  bool
	}
	journal := make([]undo, 0, len(members))
	for _, m := range members {
		prev, existed := im.store.Get(m.MemberNo)
		if err := im.store.Put(m); err != nil {
			for i := len(journal) - 1; i >= 0; i-- {
				if journal[i].existed {
					_ = im.store.Put(journal[i].prev)
				} else if canDelete {
					_ = deleter.Delete(journal[i].memberNo)
				}
			}
			return err
		}
		journal = append(journal, undo{memberNo: m.MemberNo, prev: prev, existed: existed})
	}
	return nil
}

type rowClass int

const (
	classRejected rowClass = iota
	classUnchanged
	classImport
)

// classifyRow validates one record and compares it with the store. seen holds
// the member numbers of earlier records in the file.
//
// member_no carries up to three independent checks with a fixed priority:
// invalid_format outranks duplicate_in_batch, which outranks conflict.
func (im *Importer) classifyRow(rec csvRecord, idx map[string]int, headerLen int, today time.Time, seen map[string]bool) (Member, []errorEntry, rowClass) {
	if len(rec.fields) != headerLen {
		// A field-count mismatch is the only finding for this row; no field,
		// member_no included, is validated further.
		return Member{}, []errorEntry{{Line: rec.line, Field: "row", Code: "column_count"}}, classRejected
	}

	m := Member{
		MemberNo: rec.fields[idx["member_no"]],
		Phone:    rec.fields[idx["phone"]],
		Level:    rec.fields[idx["level"]],
		JoinedOn: rec.fields[idx["joined_on"]],
	}
	if nameIdx, ok := idx["name"]; ok {
		m.Name = rec.fields[nameIdx]
	}

	var errs []errorEntry
	add := func(field, code string) {
		errs = append(errs, errorEntry{Line: rec.line, Field: field, Code: code})
	}

	memberNoValid := validMemberNo(m.MemberNo)
	memberNoDuplicate := false
	switch {
	case !memberNoValid:
		add("member_no", "invalid_format")
	case seen[m.MemberNo]:
		memberNoDuplicate = true
		add("member_no", "duplicate_in_batch")
	}
	// Register even a malformed number: a later identical value is a
	// duplicate regardless of whether the earlier row was itself valid.
	seen[m.MemberNo] = true

	if !validPhone(m.Phone) {
		add("phone", "invalid_format")
	}
	if !validLevel(m.Level) {
		add("level", "invalid_value")
	}
	if date, ok := parseDate(m.JoinedOn); !ok {
		add("joined_on", "invalid_date")
	} else if date.After(today) {
		add("joined_on", "in_future")
	}
	if nameIdx, hasName := idx["name"]; hasName {
		if name := rec.fields[nameIdx]; name != "" && utf8Len(name) > 20 {
			add("name", "invalid_length")
		}
	}

	// The store check on member_no is the third of its three codes and is only
	// relevant when the number is well formed and not already a duplicate in
	// the file. It is independent of the other fields' validation: a row can
	// carry, say, a bad phone and a member_no conflict, and both are reported.
	unchanged := false
	if memberNoValid && !memberNoDuplicate {
		if existing, found := im.store.Get(m.MemberNo); found {
			same := existing.Phone == m.Phone &&
				existing.Level == m.Level &&
				existing.JoinedOn == m.JoinedOn &&
				existing.Name == m.Name
			if same {
				unchanged = true
			} else {
				add("member_no", "conflict")
			}
		}
	}

	// Sort this row's findings into the canonical field order. A row adds at
	// most one code per field, so a simple stable sort by field rank suffices.
	sortFindings(errs)
	if len(errs) > 0 {
		return m, errs, classRejected
	}
	if unchanged {
		return m, nil, classUnchanged
	}
	return m, nil, classImport
}

// fieldRank returns the report position of a field, or a large value for the
// synthetic row-level field so it sorts last if it ever mixes with others.
func fieldRank(field string) int {
	for i, f := range fieldOrder {
		if f == field {
			return i
		}
	}
	return len(fieldOrder)
}

func sortFindings(errs []errorEntry) {
	for i := 1; i < len(errs); i++ {
		for j := i; j > 0 && fieldRank(errs[j].Field) < fieldRank(errs[j-1].Field); j-- {
			errs[j], errs[j-1] = errs[j-1], errs[j]
		}
	}
}

func duplicateColumns(names []string) []string {
	counts := make(map[string]int, len(names))
	for _, n := range names {
		counts[n]++
	}
	var dups []string
	for n, count := range counts {
		if count > 1 {
			dups = append(dups, n)
		}
	}
	sortStrings(dups)
	return dups
}

func missingColumns(idx map[string]int) []string {
	var missing []string
	for _, name := range requiredColumns {
		if _, ok := idx[name]; !ok {
			missing = append(missing, name)
		}
	}
	sortStrings(missing)
	return missing
}

// sortStrings is a small insertion sort; the lists involved have at most five
// entries, and it keeps the import list minimal.
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func validMemberNo(s string) bool {
	if len(s) < 6 || len(s) > 12 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func validPhone(s string) bool {
	if len(s) != 11 || s[0] != '1' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validLevel(s string) bool {
	return s == "basic" || s == "silver" || s == "gold"
}

// parseDate accepts exactly yyyy-mm-dd and rejects impossible calendar dates
// such as 2026-02-30 by round-tripping through time.Date.
func parseDate(s string) (time.Time, bool) {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return time.Time{}, false
	}
	for i := 0; i < len(s); i++ {
		if i == 4 || i == 7 {
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return time.Time{}, false
		}
	}
	year, _ := strconv.Atoi(s[0:4])
	month, _ := strconv.Atoi(s[5:7])
	day, _ := strconv.Atoi(s[8:10])
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if t.Year() != year || int(t.Month()) != month || t.Day() != day {
		return time.Time{}, false
	}
	return t, true
}

// utf8Len counts Unicode code points without importing unicode/utf8.
func utf8Len(s string) int {
	n := 0
	for i := 0; i < len(s); {
		b := s[i]
		width := 1
		switch {
		case b < 0x80:
			width = 1
		case b < 0xE0:
			width = 2
		case b < 0xF0:
			width = 3
		default:
			width = 4
		}
		i += width
		n++
	}
	return n
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
