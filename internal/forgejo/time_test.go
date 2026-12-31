package forgejo

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTime(t *testing.T) {
	t.Parallel()

	notSet := []string{
		`null`,
		// Runs of version 15.
		`"1970-01-01T00:00:00Z"`,
		// Cron tasks and mirrors.
		`"0001-01-01T00:00:00Z"`,
		// The same instants in the time zone of a server.
		`"1970-01-01T01:00:00+01:00"`,
		`"1969-12-31T19:00:00-05:00"`,
		`"0001-01-01T00:53:00+00:53"`,
		`"0000-12-31T19:04:00-04:56"`,
	}
	for _, text := range notSet {
		// An old value must go away.
		got := Time{time.Now()}
		if err := json.Unmarshal([]byte(text), &got); err != nil || !got.IsZero() {
			t.Errorf("%s = %v, %v, want not set", text, got, err)
		}
	}

	var got Time
	if err := json.Unmarshal([]byte(`"2026-07-15T12:30:05+02:00"`), &got); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 7, 15, 10, 30, 5, 0, time.UTC); !got.Equal(want) {
		t.Errorf("time %v, want %v", got, want)
	}

	for _, text := range []string{`""`, `"yesterday secret"`, `12`, `{}`} {
		err := json.Unmarshal([]byte(text), &got)
		if err == nil {
			t.Errorf("%s: want an error", text)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("the error contains the input: %v", err)
		}
	}
}

func FuzzTime(f *testing.F) {
	for _, seed := range []string{
		`null`, `"1970-01-01T00:00:00Z"`, `"0001-01-01T00:00:00Z"`, `"2026-07-15T12:30:05.5+02:00"`,
		`"9999-12-31T23:59:59-23:59"`, `"1970-01-01T01:00:00+01:00"`, `""`, `0`, `"`, `[]`,
		`"0001-12-31T00:00:00-24:00"`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var parsed Time
		if err := parsed.UnmarshalJSON(data); err != nil {
			if !parsed.IsZero() {
				t.Errorf("%q: an error and the value %v", data, parsed)
			}
			return
		}
		if parsed.IsZero() {
			return
		}
		if parsed.UTC().Year() <= 1 || parsed.Unix() == 0 {
			t.Errorf("%q: %v must be not set", data, parsed)
		}
		// A time that is set keeps its instant through JSON. Go reads some times
		// that it cannot write, for example with the zone -24:00. The exporter
		// never writes a time as JSON.
		encoded, err := json.Marshal(parsed)
		if err != nil {
			return
		}
		var again Time
		if err := json.Unmarshal(encoded, &again); err != nil || !again.Equal(parsed.Time) {
			t.Errorf("%q: %v becomes %v, %v", data, parsed, again, err)
		}
	})
}
