package quiz

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const MaxCSVRows = 500

// ParseCSV reads questions from CSV. Columns (header row required, any order):
// type (text|mcq), question, options (mcq only, separated by |), answer, points, arm_delay_ms.
// For mcq the answer is the correct option as a letter (A-F), a 1-based number, or the option text.
// For text the answer is optional reference text. points/arm_delay_ms default to 10/1500.
// Either every row is valid or none is returned, with one message per bad row.
func ParseCSV(r io.Reader) ([]Question, []string) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.TrimLeadingSpace = true
	rows, err := cr.ReadAll()
	if err != nil {
		return nil, []string{"not a valid CSV file: " + err.Error()}
	}
	if len(rows) == 0 {
		return nil, []string{"the file is empty"}
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "\ufeff")))] = i
	}
	for _, need := range []string{"type", "question"} {
		if _, ok := col[need]; !ok {
			return nil, []string{fmt.Sprintf("missing required column %q in the header row", need)}
		}
	}
	if len(rows)-1 > MaxCSVRows {
		return nil, []string{fmt.Sprintf("too many rows (max %d)", MaxCSVRows)}
	}
	get := func(row []string, name string) string {
		if i, ok := col[name]; ok && i < len(row) {
			return strings.TrimSpace(row[i])
		}
		return ""
	}

	var out []Question
	var errs []string
	for n, row := range rows[1:] {
		line := n + 2
		if strings.TrimSpace(strings.Join(row, "")) == "" {
			continue
		}
		q, err := csvQuestion(row, get)
		if err == nil {
			err = q.Validate()
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("row %d: %v", line, err))
			continue
		}
		out = append(out, q)
	}
	if len(errs) == 0 && len(out) == 0 {
		errs = []string{"no questions found"}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return out, nil
}

func csvQuestion(row []string, get func([]string, string) string) (Question, error) {
	q := Question{Type: strings.ToLower(get(row, "type")), Body: get(row, "question"), Points: 10, ArmDelayMS: 1500}
	for name, dst := range map[string]*int{"points": &q.Points, "arm_delay_ms": &q.ArmDelayMS} {
		if v := get(row, name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return q, fmt.Errorf("%s must be a whole number", name)
			}
			*dst = n
		}
	}
	answer := get(row, "answer")
	switch q.Type {
	case "text":
		q.Answer = answer
	case "mcq":
		for _, o := range strings.Split(get(row, "options"), "|") {
			if o = strings.TrimSpace(o); o != "" {
				q.Options = append(q.Options, o)
			}
		}
		i, err := correctIndex(answer, q.Options)
		if err != nil {
			return q, err
		}
		q.CorrectIndex = &i
	default:
		return q, errors.New(`type must be "text" or "mcq"`)
	}
	return q, nil
}

func correctIndex(answer string, options []string) (int, error) {
	if answer == "" {
		return 0, errors.New("mcq needs an answer (A-F, 1-6, or the option text)")
	}
	if len(answer) == 1 {
		if c := strings.ToUpper(answer)[0]; c >= 'A' && c <= 'F' {
			return int(c - 'A'), nil
		}
	}
	if n, err := strconv.Atoi(answer); err == nil {
		return n - 1, nil // range is checked by Validate
	}
	for i, o := range options {
		if strings.EqualFold(o, answer) {
			return i, nil
		}
	}
	return 0, fmt.Errorf("answer %q does not match any option", answer)
}
