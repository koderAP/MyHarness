package main

import "testing"

func TestFilterSlashCommands(t *testing.T) {
	all := filterSlashCommands("/")
	if len(all) != len(slashCommands) {
		t.Fatalf("got %d commands for '/', want %d", len(all), len(slashCommands))
	}
	bMatches := filterSlashCommands("/b")
	if len(bMatches) != 2 || bMatches[0].Cmd != "/backend" || bMatches[1].Cmd != "/budget" {
		t.Fatalf("unexpected /b matches: %+v", bMatches)
	}
	// Once user types a space to enter args, menu should close cleanly.
	if got := filterSlashCommands("/backend claude"); len(got) != 0 {
		t.Fatalf("expected menu closed after space, got %+v", got)
	}
	// Multi-line pasted text must never trigger slash menu.
	if got := filterSlashCommands("/foo\nbar"); len(got) != 0 {
		t.Fatalf("expected menu closed on multi-line paste, got %+v", got)
	}
}

func TestCursorLineColAndInsertRune(t *testing.T) {
	var buf []rune
	for _, r := range "line1\nline2" {
		buf = insertRune(buf, len(buf), r)
	}
	l, c := cursorLineCol(buf, len(buf))
	if l != 1 || c != 5 {
		t.Fatalf("cursorLineCol = (%d,%d), want (1,5)", l, c)
	}
	l0, c0 := cursorLineCol(buf, 3)
	if l0 != 0 || c0 != 3 {
		t.Fatalf("cursorLineCol(3) = (%d,%d), want (0,3)", l0, c0)
	}
}

func TestAtFileAutocomplete(t *testing.T) {
	buf := []rune("Review @paper/ie")
	start, q, ok := extractAtToken(buf, len(buf))
	if !ok || start != 7 || q != "paper/ie" {
		t.Fatalf("extractAtToken = (%d, %q, %v)", start, q, ok)
	}
	// Email address must not trigger @file dropdown.
	email := []rune("mail foo@bar")
	if _, _, ok := extractAtToken(email, len(email)); ok {
		t.Fatalf("expected email to not trigger @file menu")
	}

	files := []string{"README.md", "paper/ieee.pdf", "paper/fig1.png", "src/main.go"}
	got := filterFileMentions(files, "ieee", 8)
	if len(got) != 1 || got[0] != "paper/ieee.pdf" {
		t.Fatalf("filterFileMentions = %v, want [paper/ieee.pdf]", got)
	}
}
