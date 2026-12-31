package inbox

import (
	"strings"
	"testing"
)

func TestLookalike(t *testing.T) {
	const unseen = "cannot be seen or that changes the reading direction"
	for _, c := range []struct {
		name, text string
		want       string // "" = ordinary text
		at         int
	}{
		{"a Cyrillic letter", "j\u043ehn.tester@example.com", "Latin and Cyrillic letters", 1},
		{"a Cyrillic letter first", "\u0430da@example.com", "Latin and Cyrillic letters", 0},
		{"a Greek letter", "exam\u03c1le.com", "Latin and Greek letters", 4},
		{"an Armenian letter", "hell\u0585", "Latin and Armenian letters", 4},
		{"a Cherokee letter", "\u13aaeb", "Latin and Cherokee letters", 0},
		{"a full-width letter", "j\uff4fhn@example.com", "Latin and full-width letters", 1},
		{"after digits", "web2\u0430", "Latin and Cyrillic letters", 4},
		{"behind a mark", "a\u0301\u0430", "Latin and Cyrillic letters", 2},
		{"a digit between", "a1\u0430", "Latin and Cyrillic letters", 2},
		{"behind an apostrophe that is a letter", "a\u02bc\u0430", "Latin and Cyrillic letters", 2},
		{"behind a letter of another script", "A社j\u043ehn", "Latin and Cyrillic letters", 3},
		{"behind a soft hyphen", "web\u00ad\u0430", "Latin and Cyrillic letters", 4},
		{"in a later word", "Отчёт for \u0430da", "Latin and Cyrillic letters", 10},
		{"a zero-width space", "ada\u200b@example.com", unseen, 3},
		{"a byte order mark", "\ufeffada", unseen, 0},
		{"a bidi override", "ada\u202emoc.elpmaxe", unseen, 3},
		{"a joiner between letters", "a\u200dda", unseen, 1},
		{"a joiner at the end", "ada\u200d", unseen, 3},
		{"an invisible letter", "ada\u3164", unseen, 3},
		{"a selector after a letter", "ada\ufe0f@example.com", unseen, 3},
		{"a selector for ideographs after a letter", "ada\U000e0100@example.com", unseen, 3},
		{"a Mongolian selector after a letter", "ada\u180b@example.com", unseen, 3},
		{"a selector first", "\ufe0fada", unseen, 0},
		{"a selector after a digit", "ada1\ufe0f@example.com", unseen, 4},
		{"a selector after a sign", "ada+\ufe0fweb@example.com", unseen, 4},
		{"a second selector", "\u2764\ufe0f\ufe0f", unseen, 2},
		{"a second Mongolian selector", "\u1820\u180b\u180b", unseen, 2},
		{"a selector for ideographs after an emoji", "\u2764\U000e0100", unseen, 1},
		{"hidden tag characters", "ada\U000e0061\U000e0062", unseen, 3},
		{"text hidden behind a flag", "\U0001f3f4\U000e0067\U000e0062\U000e0065\U000e006e\U000e0067\U000e0061\U000e0062", unseen, 7},

		{"nothing", "", "", 0},
		{"accents and signs", "naïve café – 5 €", "", 0},
		{"a combined accent", "cafe\u0301", "", 0},
		{"a Russian sentence", "Привет! Это обычное предложение на русском языке.", "", 0},
		{"Latin and Russian words", "Отчёт из Amazon: SMS-код, report_отчёт.pdf", "", 0},
		{"Greek", "Καλημέρα κόσμε", "", 0},
		{"units and formulas", "10 kΩ, 5 \u2126m, 5 μm, 5 µm, Δt = 2πr", "", 0},
		{"full-width words", "ＡＢＣ abc", "", 0},
		{"Japanese with a Latin word", "Amazon の 商品", "", 0},
		{"Japanese next to a Latin letter", "Tシャツ", "", 0},
		{"Japanese between Latin and full-width letters", "A社とＢ社", "", 0},
		{"a Japanese word between them", "Webサイトとｗｅｂ", "", 0},
		{"Chinese next to Latin letters", "使用API接口", "", 0},
		{"Persian with a non-joiner", "می\u200cخواهم", "", 0},
		{"Hindi with a joiner", "क्\u200dष", "", 0},
		{"Hebrew and Arabic", "שלום، مرحبا", "", 0},
		{"a soft hyphen", "co\u00adoperate", "", 0},
		{"an emoji family", "ok \U0001f468\u200d\U0001f469\u200d\U0001f467", "", 0},
		{"an emoji with a colour", "\U0001f469\U0001f3fd\u200d\U0001f4bb \u2764\ufe0f\u200d\U0001f525", "", 0},
		{"emoji with a selector", "\u2764\ufe0f \u00a9\ufe0f \u2139\ufe0f \u203c\ufe0f \u3030\ufe0f \u260e\ufe0e", "", 0},
		{"keycaps", "1\ufe0f\u20e3 #\ufe0f\u20e3 *\ufe0f\u20e3", "", 0},
		{"an ideograph with a selector", "葛\U000e0100城市", "", 0},
		{"Mongolian with a selector", "\u1820\u180b\u1821", "", 0},
		{"the flag of Wales", "\U0001f3f4\U000e0067\U000e0062\U000e0077\U000e006c\U000e0073\U000e007f ok", "", 0},
	} {
		got, at := lookalike([]rune(c.text))
		if (got == "") != (c.want == "") || !strings.Contains(got, c.want) || at != c.at {
			t.Errorf("%s: %q at %d, want %q at %d", c.name, got, at, c.want, c.at)
		}
	}
}

// The flag is for every call, whichever way its parameters are bounded, and
// its reason names the place and writes the value out.
func TestLookalikeFlag(t *testing.T) {
	const bad = "j\u043ehn.tester@example.com"
	const shown = `mixes Latin and Cyrillic letters in one word: "j\u043ehn.tester@example.com".`
	for _, c := range []struct {
		name, tool string
		params     map[string]any
		want       string // "" = no flag
	}{
		{"a value", "people.update", map[string]any{"email": bad}, `The "email" parameter ` + shown},
		{"beside another red flag", "people.remove", map[string]any{"email": bad}, `The "email" parameter ` + shown},
		{"inside a value", "people.update", map[string]any{"rows": []any{map[string]any{"to": []any{"ada@example.com", bad}}}}, `The "rows" parameter ` + shown},
		{"a choice", "people.update", map[string]any{"email": map[string]any{"in": []any{"ada@example.com", bad}}}, `The "email" parameter ` + shown},
		{"inside a choice", "people.update", map[string]any{"who": map[string]any{"in": []any{map[string]any{"email": bad}}}}, `The "who" parameter ` + shown},
		{"a prefix", "people.update", map[string]any{"email": map[string]any{"prefix": bad}}, `The "email" parameter ` + shown},
		{"a parameter name", "people.update", map[string]any{"\u0435mail": "ada@example.com"}, `The parameter name mixes Latin and Cyrillic letters in one word: "\u0435mail".`},
		{"a name inside a value", "people.update", map[string]any{"who": map[string]any{"\u0435mail": "x"}}, `A name inside the "who" parameter mixes Latin and Cyrillic letters in one word: "\u0435mail".`},
		{"a character that is not seen", "people.update", map[string]any{"email": "ada\u200b@example.com"},
			`The "email" parameter holds a character that cannot be seen or that changes the reading direction: "ada\u200b@example.com".`},
		{"quotes and a long text", "people.update", map[string]any{"body": strings.Repeat("a \"b\" ", 200) + bad + strings.Repeat(" c", 200)},
			`The "body" parameter mixes Latin and Cyrillic letters in one word: …" a \"b\" a \"b\" a \"b\" a \"b\" a \"b\" j\u043ehn.tester@example.com c c c c c"….`},

		{"ordinary text", "people.update", map[string]any{"email": "ada@example.com", "text": "Привет, naïve café \U0001f600", "count": 3, "any": map[string]any{"any": true}}, ""},
	} {
		tr := ToolRequest{Tool: c.tool, Params: map[string]Constraint{}}
		for k, v := range c.params {
			p, err := ParseConstraint(v)
			if err != nil {
				t.Fatal(err)
			}
			tr.Params[k] = p
		}
		flags := RuleFlags(tr)
		if c.want == "" {
			if has(labels(flags), FlagLookalike) {
				t.Errorf("%s: flags %+v", c.name, flags)
			}
			continue
		}
		// It is the first one: the card shows the reason of the first red flag.
		if len(flags) == 0 || flags[0] != (Flag{Level: LevelRed, Label: FlagLookalike, Why: c.want, Source: "rule"}) {
			t.Errorf("%s: flags %+v, want first %s", c.name, flags, c.want)
		}
	}
}
