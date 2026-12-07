package celltext

import (
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
)

// TestParseRefusesTimestampOutsideNanosRange checks that Parse refuses a
// timestamp that RFC 3339 can write and int64 nanoseconds cannot hold, on
// both sides of the range.
func TestParseRefusesTimestampOutsideNanosRange(t *testing.T) {
	f := arrow.Field{Name: "t", Type: &arrow.TimestampType{Unit: arrow.Nanosecond}}
	// 2262-04-11T23:47:16.854775807Z is the last time int64 nanoseconds
	// hold, and 1677-09-21T00:12:43.145224192Z the first.
	for _, s := range []string{"2300-01-01T00:00:00Z", "1600-01-01T00:00:00Z"} {
		if a, err := Parse(f, s); err == nil {
			a.Release()
			t.Errorf("Parse(%q) succeeded, want an error", s)
		}
	}
}
