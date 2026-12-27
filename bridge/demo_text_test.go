package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/rs/zerolog"
)

func useDemoLocale(t *testing.T, locale string) {
	t.Helper()
	previous := demoLocale
	demoLocale = locale
	t.Cleanup(func() { demoLocale = previous })
}

func TestEveryDemoTextHasAnEnglishVersion(t *testing.T) {
	var texts []string
	texts = append(texts, demoLines...)
	for _, p := range append(append([]demoPerson{}, demoPeople...), demoStrangers...) {
		texts = append(texts, p.Name, p.FirstName)
	}
	for _, spec := range demoThreadSpecs {
		if spec.Name != "" {
			texts = append(texts, spec.Name)
		}
	}
	for _, link := range demoLinks {
		texts = append(texts, link.url, link.title, link.description, link.source)
	}
	files, err := filepath.Glob("demo*.go")
	if err != nil || len(files) < 5 {
		t.Fatalf("demo sources not found: %v %v", files, err)
	}
	literal := regexp.MustCompile(`demoText\(("(?:[^"\\]|\\.)*")\)`)
	found := 0
	for _, file := range files {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range literal.FindAllStringSubmatch(string(source), -1) {
			text, err := strconv.Unquote(match[1])
			if err != nil {
				t.Fatal(err)
			}
			texts = append(texts, text)
			found++
		}
	}
	if found < 20 {
		t.Fatalf("only %d demoText calls found", found)
	}
	for _, text := range texts {
		if demoEnglish[text] == "" {
			t.Errorf("no English version of %q", text)
		}
	}
}

func TestEnglishDemoShowsNoFrenchText(t *testing.T) {
	useDemoLocale(t, LocaleEnglish)
	d := NewDemoBackend(t.TempDir(), "", NewOutput(&syncBuffer{}, zerolog.Nop()), zerolog.Nop())
	french := regexp.MustCompile(`[éèêàçôûîù«»]`)
	check := func(text string) {
		if text != "Quai Napoléon III, 74000 Annecy, France" && french.MatchString(text) {
			t.Errorf("French text in the English demo: %q", text)
		}
	}
	check(d.user.Name)
	for _, thread := range d.store.ListThreads(0) {
		check(thread.Name)
		check(thread.Snippet)
		for _, msg := range d.store.Messages(thread.ID, 0, 0) {
			check(msg.Text)
			check(msg.SenderName)
			for _, att := range msg.Attachments {
				check(att.Title)
				check(att.Description)
			}
		}
	}
	if name := d.store.ContactName(demoPeople[0].ID); name != "Emily Carter" {
		t.Errorf("contact name = %q", name)
	}
}
