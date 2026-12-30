package main

import (
	"errors"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Skip words keep release files away by their name, such as "android" or ".dmg".
// A project without words of its own uses the default ones from the web page.
// Files that are saved already are never deleted because of a skip word.

// splitSkip takes the words apart: commas and spaces both separate them.
func splitSkip(text string) []string {
	var words []string
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if !seen[w] {
			seen[w] = true
			words = append(words, w)
		}
	}
	return words
}

// parseSkip reads the words that a user typed. No words means skip nothing.
func parseSkip(text string) ([]string, error) {
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) > 500 {
		return nil, errors.New("the words to skip must be normal text of at most 500 characters")
	}
	words := splitSkip(text)
	for _, w := range words {
		if strings.ContainsFunc(w, unicode.IsControl) {
			return nil, errors.New("the words to skip must be normal text")
		}
		if utf8.RuneCountInString(w) < 2 {
			return nil, errors.New("a word to skip needs at least 2 characters, a single one would skip nearly every file")
		}
	}
	return words, nil
}

// skipOption writes the words the way they stand in the project list.
func skipOption(words []string) string {
	var out []string
	for _, w := range words {
		out = append(out, url.QueryEscape(w))
	}
	return "skip=" + strings.Join(out, ",")
}

func skipText(words []string) string { return strings.Join(words, ", ") }

// skips tells whether a release file has one of the project's skip words in its name.
func (p project) skips(file string) bool {
	file = strings.ToLower(file)
	for _, w := range p.skip {
		if strings.Contains(file, strings.ToLower(w)) {
			return true
		}
	}
	return false
}

func (s *settings) defaultSkip() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.own.Skip
}

func (s *settings) setDefaultSkip(text string) error {
	words, err := parseSkip(text)
	if err != nil {
		return err
	}
	return s.saveOwn(func(own *saved) { own.Skip = words })
}
