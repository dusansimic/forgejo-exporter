package forgejo

import (
	"errors"
	"time"
)

// Time is a time of the Forgejo API. The zero value means "not set": use IsZero.
//
// Forgejo has three forms for a time that is not set: null, the start of 1970
// and the start of the year 1.
type Time struct {
	time.Time
}

// UnmarshalJSON implements json.Unmarshaler.
func (t *Time) UnmarshalJSON(data []byte) error {
	t.Time = time.Time{}
	if string(data) == "null" {
		return nil
	}
	var parsed time.Time
	if err := parsed.UnmarshalJSON(data); err != nil {
		// The error of the parser contains the input.
		return errors.New("a time is not in the RFC 3339 format")
	}
	// Compare the instant and not the text. Forgejo writes times in its own
	// time zone, so "not set" can be 1970-01-01T01:00:00+01:00.
	if u := parsed.UTC(); u.Year() <= 1 || u.Unix() == 0 {
		return nil
	}
	t.Time = parsed
	return nil
}
