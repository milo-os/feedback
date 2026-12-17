// Package similar decides which posts are about the same thing as a draft
// of feedback, so a client can offer a vote for one instead of sending it
// again. The cloud portal has the same rules in its feedback adapter.
package similar

import (
	"regexp"
	"slices"
	"strings"
)

const (
	// bodyRunes is how much of a draft's body joins its title in a query.
	bodyRunes = 200
	// maxKeywords is how many keywords a query carries.
	maxKeywords = 12
)

// filler is the words that say nothing about what a request is about.
// Search matches on keywords, so leaving these in a query ranks posts by
// "and" and "new".
var filler = func() map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.Fields(`
		a an the and or but nor of to in on at for from with without by as into onto over under up out off
		is are was were be been being am it its this that these those there here
		i me my we us our you your they them their he she his her
		do does did done have has had can could should would will shall may might must
		not no yes if then than so too very just also again still only even ever never always
		when what which who whom whose where why how
		like want wants need needs please make makes let lets get gets add adds use uses able
		new more some any all each every other another same such thing things way`) {
		words[word] = true
	}
	return words
}()

// word keeps a name such as node.js, sign-up or c++ in one piece.
var word = regexp.MustCompile(`[\p{L}\p{N}](?:[\p{L}\p{N}.+#-]*[\p{L}\p{N}+#])?`)

// keywords is the words of a text that say what it is about, lower case, in
// order and without repeats, with the form each is compared by.
func keywords(text string) (words, stems []string) {
	for _, w := range word.FindAllString(strings.ToLower(text), -1) {
		if len(w) < 2 || filler[w] {
			continue
		}
		if stem := stem(w); !slices.Contains(stems, stem) {
			words, stems = append(words, w), append(stems, stem)
		}
	}
	return words, stems
}

// stem is a word without a plural s, so "hostnames" and "hostname" compare
// equal. It isn't always a word ("statu"), so it is never searched for.
func stem(w string) string {
	if len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") {
		return strings.TrimSuffix(w, "s")
	}
	return w
}

// Query is what to search for to find posts like a draft: the keywords of
// its title and the start of its body. It is "" when the draft doesn't say
// anything to search for yet.
func Query(title, body string) string {
	r := []rune(body)
	words, _ := keywords(title + " " + string(r[:min(len(r), bodyRunes)]))
	return strings.Join(words[:min(len(words), maxKeywords)], " ")
}

// Matches reports whether a post that search returned is about the same
// thing as a draft. Search always returns its best guesses, and its scores
// don't tell a real match from one shared word, so the post's title has to
// share at least two keywords with the draft, and at least half of
// whichever has fewer.
func Matches(title, body, postTitle string) bool {
	_, wanted := keywords(title + " " + body)
	_, offered := keywords(postTitle)
	shorter := min(len(wanted), len(offered))
	if shorter == 0 {
		return false
	}
	shared := 0
	for _, w := range wanted {
		if slices.Contains(offered, w) {
			shared++
		}
	}
	return shared >= min(2, shorter) && shared*2 >= shorter
}
