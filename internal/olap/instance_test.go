package olap

import (
	"testing"

	"pgregory.net/rapid"
)

// TestSpillDirectoryIsPerUser checks that two users get the same spill
// directory only when both their cluster URI and their username are the same.
func TestSpillDirectoryIsPerUser(t *testing.T) {
	// The few short strings over four characters draw equal pairs often. They
	// also draw different pairs that join to one text, such as "a b", "" and
	// "a", "b ".
	part := rapid.StringOfN(rapid.SampledFrom([]rune(`ab "`)), 0, 3, -1)
	rapid.Check(t, func(t *rapid.T) {
		uri, otherURI := part.Draw(t, "uri"), part.Draw(t, "other uri")
		user, otherUser := part.Draw(t, "user"), part.Draw(t, "other user")
		same := userSpillDirectory("root", uri, user) == userSpillDirectory("root", otherURI, otherUser)
		if want := uri == otherURI && user == otherUser; same != want {
			t.Fatalf("(%q, %q) and (%q, %q): same directory %t, want %t", uri, user, otherURI, otherUser, same, want)
		}
	})
}
