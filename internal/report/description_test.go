package report

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestADescriptionThatFitsStaysAsItIs(t *testing.T) {
	t.Parallel()

	for _, s := range []string{
		"",
		strings.Repeat("a", maxDescription),
		// 140 characters of 2 bytes each: over 140 bytes, still 140 characters
		strings.Repeat("ü", maxDescription),
	} {
		if got := FitDescription(s); got != s {
			t.Errorf("%d characters changed to %q", utf8.RuneCountInString(s), got)
		}
	}
}

func TestALongDescriptionIsCutAfterAWord(t *testing.T) {
	t.Parallel()

	// the text the backend suite once had, cut at the limit in the middle of a word
	s := "627 of 905 slices ran, all passed, interface-methods left out 67, method-sets left out 12, " +
		"pure-functions left out 124, pure-initialisers left out 3"

	got := FitDescription(s)

	want := "627 of 905 slices ran, all passed, interface-methods left out 67, method-sets left out 12, " +
		"pure-functions left out 124, pure-initialisers…"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}

	if n := utf8.RuneCountInString(got); n > maxDescription {
		t.Errorf("%d characters", n)
	}
}

func TestAPrefixedDescriptionFitsAgain(t *testing.T) {
	t.Parallel()

	s := FitDescription("train 13: " + strings.Repeat("word ", 28))

	if n := utf8.RuneCountInString(s); n > maxDescription || !strings.HasPrefix(s, "train 13: word") || !strings.HasSuffix(s, "word…") {
		t.Errorf("%d characters: %q", n, s)
	}
}

func TestALongMultiByteDescriptionIsCutBetweenCharacters(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"words":                             strings.Repeat("Prüfung läuft ", 20),
		"one word of three-byte characters": strings.Repeat("\u8a66", 200),
		"four-byte characters":              strings.Repeat("🚂", 141),
	}

	for name, s := range cases {
		got := FitDescription(s)

		if !utf8.ValidString(got) || utf8.RuneCountInString(got) > maxDescription || !strings.HasSuffix(got, ellipsis) {
			t.Errorf("%s: %d characters, valid %v: %q", name, utf8.RuneCountInString(got), utf8.ValidString(got), got)
		}

		if !strings.HasPrefix(s, strings.TrimSuffix(got, ellipsis)) {
			t.Errorf("%s: %q isn't the text's start", name, got)
		}
	}

	if got := FitDescription(cases["words"]); !strings.HasSuffix(got, "läuft…") && !strings.HasSuffix(got, "Prüfung…") {
		t.Errorf("cut inside a word: %q", got)
	}

	if got := FitDescription(cases["one word of three-byte characters"]); utf8.RuneCountInString(got) != maxDescription {
		t.Errorf("a word longer than the room is cut at the room's end: %d characters", utf8.RuneCountInString(got))
	}
}

func TestACommaBeforeTheCutGoes(t *testing.T) {
	t.Parallel()

	// the room ends right after "x," so a space follows a comma there
	s := strings.Repeat("x", maxDescription-2) + ", and more"

	if got := FitDescription(s); got != strings.Repeat("x", maxDescription-2)+ellipsis {
		t.Errorf("%q", got)
	}
}
