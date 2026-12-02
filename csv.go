package importapi

import "errors"

// errMalformedCSV reports input that does not follow the CSV quoting rules.
var errMalformedCSV = errors.New("malformed csv")

// csvRecord is one logical CSV record together with the 1-based physical line
// on which the record starts. A record whose field contains an embedded
// newline therefore reports the line of its first physical line.
type csvRecord struct {
	fields []string
	line   int
}

// parseCSV parses the whole body in one pass. It is deliberately hand written
// (rather than using encoding/csv) because the import report must point at
// physical line numbers: embedded newlines and blank lines both consume line
// numbers, and encoding/csv does not expose that information.
//
// Rules implemented:
//   - a UTF-8 BOM is only stripped from the very start of the file;
//   - a field is quoted only when its first character is '"' (no trimming);
//   - inside a quoted field "" is a literal quote;
//   - line breaks inside a quoted field are normalised to '\n';
//   - CRLF, bare LF and bare CR all end a physical line;
//   - a physical line made up only of spaces/tabs is blank and is not a record;
//   - unterminated quotes and stray quote characters are malformed input.
func parseCSV(data []byte) ([]csvRecord, error) {
	data = trimBOM(data)
	var records []csvRecord
	n := len(data)
	i := 0
	line := 1

	for i < n {
		// Skip blank physical lines between records. Blank means truly empty
		// or made of spaces/tabs only. A blank line still consumes a line
		// number so later reports stay aligned with the original file.
		j := i
		for j < n && (data[j] == ' ' || data[j] == '\t') {
			j++
		}
		if j >= n {
			break
		}
		if data[j] == '\r' || data[j] == '\n' {
			next, ok := advanceNewline(data, j)
			if !ok {
				break
			}
			i = next
			line++
			continue
		}

		startLine := line
		var fields []string
		for {
			field, next, newlines, err := parseField(data, i)
			if err != nil {
				return nil, err
			}
			fields = append(fields, field)
			i = next
			line += newlines
			if i < n && data[i] == ',' {
				i++
				continue
			}
			break
		}
		records = append(records, csvRecord{fields: fields, line: startLine})

		// Consume the line break that terminates the record, if any.
		if next, ok := advanceNewline(data, i); ok {
			i = next
			line++
		} else {
			break
		}
	}
	return records, nil
}

// parseField parses a single field starting at i. It returns the field value,
// the index just past the field (at a comma, a line break, or EOF), the number
// of physical line breaks consumed inside a quoted field, and any parse error.
func parseField(data []byte, i int) (value string, next int, newlines int, err error) {
	n := len(data)

	if i < n && data[i] == '"' {
		// Quoted field. The opening quote is only significant here, at the
		// start of the field; leading spaces would have made it unquoted.
		var buf []byte
		i++ // opening quote
		closed := false
		for i < n {
			c := data[i]
			switch c {
			case '"':
				if i+1 < n && data[i+1] == '"' {
					buf = append(buf, '"')
					i += 2
					continue
				}
				i++
				closed = true
			case '\r', '\n':
				// Keep the line break bytes exactly as they appear in the
				// field: a CRLF file therefore contributes two characters to
				// the value, which is what field lengths are measured on.
				if c == '\r' {
					buf = append(buf, '\r')
					i++
					if i < n && data[i] == '\n' {
						buf = append(buf, '\n')
						i++
					}
				} else {
					buf = append(buf, '\n')
					i++
				}
				newlines++
				continue
			default:
				buf = append(buf, c)
				i++
				continue
			}
			break
		}
		if !closed {
			return "", 0, 0, errMalformedCSV
		}
		// Only a delimiter, a line break or EOF may follow the closing quote.
		if i < n && data[i] != ',' && data[i] != '\r' && data[i] != '\n' {
			return "", 0, 0, errMalformedCSV
		}
		return string(buf), i, newlines, nil
	}

	// Unquoted field: everything up to the next delimiter or line break is
	// literal content, including leading and trailing spaces.
	start := i
	for i < n {
		c := data[i]
		if c == ',' || c == '\r' || c == '\n' {
			break
		}
		if c == '"' {
			// A quote in the middle of an unquoted field is not valid CSV.
			return "", 0, 0, errMalformedCSV
		}
		i++
	}
	return string(data[start:i]), i, 0, nil
}

// trimBOM strips a UTF-8 byte order mark from the very start of the body only.
func trimBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

// advanceNewline returns the index after a line break starting at i and
// whether a line break was actually consumed.
func advanceNewline(data []byte, i int) (int, bool) {
	n := len(data)
	if i >= n {
		return i, false
	}
	switch data[i] {
	case '\r':
		i++
		if i < n && data[i] == '\n' {
			i++
		}
		return i, true
	case '\n':
		return i + 1, true
	}
	return i, false
}
