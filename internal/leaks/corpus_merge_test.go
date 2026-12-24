package leaks

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"testing"
)

func foldedFile(wordData, body []byte) []byte {
	return append(fmt.Appendf(nil, "sha256:%x:%x\n", sha256.Sum256(wordData), sha256.Sum256(body)), body...)
}

// Whatever state the two indexes are in, adding words gives what building
// both from all the words gives.
func TestExtendIndexEqualsAFreshIndex(t *testing.T) {
	old := []string{"CommonHelper", "QuoteBook", "commonHelper", "snakeWord"}
	sorted := linesData(old)
	for name, c := range map[string]struct {
		words, folded []byte
		added         []string
		want          []string
	}{
		"in between and at both ends": {words: sorted, folded: foldedFile(sorted, foldedWords(old)),
			added: []string{"AlphaName", "MiddleName", "zuluName"}, want: append([]string{"AlphaName", "MiddleName", "zuluName"}, old...)},
		"known words, one new in lower case only": {words: sorted, folded: foldedFile(sorted, foldedWords(old)),
			added: []string{"QuoteBook", "quoteBook"}, want: append([]string{"quoteBook"}, old...)},
		"nothing new":   {words: sorted, folded: foldedFile(sorted, foldedWords(old)), want: old},
		"no index yet":  {added: []string{"AlphaName", "zuluName"}, want: []string{"AlphaName", "zuluName"}},
		"no folded one": {words: sorted, added: []string{"AlphaName"}, want: append([]string{"AlphaName"}, old...)},
		"a folded one of other words": {words: sorted, folded: foldedFile([]byte("OtherName\n"), []byte("othername\nstaleprivateword\n")),
			added: []string{"AlphaName"}, want: append([]string{"AlphaName"}, old...)},
		"a folded one out of order": {words: sorted, folded: foldedFile(sorted, []byte("snakeword\nquotebook\ncommonhelper\n")),
			added: []string{"AlphaName"}, want: append([]string{"AlphaName"}, old...)},
		"words out of order": {words: []byte("snakeWord\nQuoteBook\ncommonHelper\nCommonHelper\n"),
			added: []string{"MiddleName"}, want: append([]string{"MiddleName"}, old...)},
		"a repeated word": {words: []byte("CommonHelper\nCommonHelper\nQuoteBook\n"),
			added: []string{"MiddleName"}, want: []string{"CommonHelper", "MiddleName", "QuoteBook"}},
		"an empty line and no newline at the end": {words: []byte("CommonHelper\n\nQuoteBook"),
			added: []string{"ZuluName"}, want: []string{"CommonHelper", "QuoteBook", "ZuluName"}},
	} {
		t.Run(name, func(t *testing.T) {
			words, folded, err := extendIndex(c.words, c.folded, c.added)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(c.want)
			if want := linesData(c.want); string(words) != string(want) {
				t.Errorf("words = %q, want %q", words, want)
			}
			if want := foldedWords(c.want); string(folded) != string(want) {
				t.Errorf("folded = %q, want %q", folded, want)
			}
		})
	}
}

// wordsByRegexp is what addWords must collect: the words of wordRe, which the
// scanned lines are read with, split at underscores.
func wordsByRegexp(data []byte) map[string]bool {
	words := map[string]bool{}
	for _, word := range wordRe.FindAll(data, -1) {
		for part := range bytes.SplitSeq(word, []byte("_")) {
			if distinctive(string(part), corpusMinLen) {
				words[string(part)] = true
			}
		}
	}
	return words
}

func FuzzAddWords(f *testing.F) {
	for _, seed := range []string{
		"", "func QuoteBook() { settleInvoice_OfClient(x) }", "0xAbCdef 12quoteBook 1_quoteBook _quoteBook quoteBook_",
		"quote_bookName__longerName _ __", "shorT shortT SHORTname", "\u0438\u043c\u044fQuoteBook \u0418quoteBook\u0418 quoteBook\xffnextName",
		"quoteBook9 q9uoteBook quote9Book 9quote_9bookName", "lastWord", "z Z 0", "zwordZ0name",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got := map[string]bool{}
		addWords(got, data)
		if want := wordsByRegexp(data); !maps.Equal(got, want) {
			t.Errorf("%q: words %v, want %v", data, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
		}
	})
}
