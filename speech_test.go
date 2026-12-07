package main

import "testing"

func TestIsGerman(t *testing.T) {
	for text, want := range map[string]bool{
		"Das Licht im Büro ist wieder aus.":           true,
		"Ich habe die Datei angepasst und getestet.":  true,
		"The office light is off again.":              false,
		"I changed the file and the tests are green.": false,
		"Fertig. Die Änderung ist committet.":         true,
	} {
		if got := isGerman(text); got != want {
			t.Errorf("%q: got %v", text, got)
		}
	}
}

func TestSpeakable(t *testing.T) {
	got := speakable("**Done.** See [the docs](http://x).\n\n```go\ncode()\n```\nBye `now`")
	if got != "Done. See the docs. Bye now" {
		t.Fatalf("%q", got)
	}
}
