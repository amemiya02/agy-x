package memory

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/lazyre"
)

// User corrections and preferences. Durable wording ("from now on", "always",
// "never", "prefer", "use X not Y") yields confident candidates that become
// active right away; one-off wording ("don't …", "… instead") yields
// low-confidence candidates that stay pending until the same correction is
// seen again (or a user approves it).

type cue struct {
	re   *lazyre.Regexp
	conf float64
}

var (
	leadFillerRE = lazyre.New(`(?i)^(?:(?:ok(?:ay)?|no|nope|nah|hey|also|and|but|so|please|pls|plz|actually|btw|note|remember|again|look|well|sorry|hmm+)\b[,:!.]*\s*)+`)
	// Requests phrased as questions that still state a rule.
	requestQRE = lazyre.New(`^(?:can|could|would|will) you (?:please )?(?:always|never|stop|use|prefer)\b`)
	excludeRE  = lazyre.New(`\b(?:never ?mind|don'?t worry|do not worry|no worries|don'?t know|do not know|don'?t understand|don'?t think|don'?t see|don'?t get it|don'?t care)\b`)
	excludeCJK = lazyre.New(`不要紧|别担心|不用担心|没关系|不知道|不明白|不清楚|気にしないで|わからない`)

	enCues = []cue{
		{lazyre.New(`\b(?:from now on|going forward|henceforth|from here on(?: out)?|in (?:the )?future|for future reference|next time|in all future)\b`), 0.8},
		{lazyre.New(`\buse\s+[^\s,.;][^.;]{0,60}?,?\s+(?:not|rather than|instead of)\s+\S`), 0.7},
		{lazyre.New(`^(?:always|never)\b|\b(?:you|we)\s+(?:should\s+|must\s+|need to\s+|have to\s+)?(?:always|never)\b|\bmake sure (?:to |that you |you )?(?:always|never)\b`), 0.7},
		{lazyre.New(`^prefer\b|\b(?:i|we)\s+(?:would |'d |do |really |strongly )?prefer\b|\bmy preference\b|\bpreferred (?:way|style|approach|tool)\b`), 0.65},
		{lazyre.New(`\bi\s+(?:always|never)\b`), 0.55},
		{lazyre.New(`\binstead\b`), 0.45},
		{lazyre.New(`^(?:don'?t|do not|stop|avoid|quit|no more)\b`), 0.35},
	}
	cjkCues = []cue{
		{lazyre.New(`从现在开始|从现在起|从今以后|从今往后|以后都|以后请|以后不要|以后一律|今后|往后都|下次(?:请|记得|不要|别)|今後|これからは|次回から`), 0.8},
		{lazyre.New(`用.{1,30}?而不是|而不是用|不要用.{1,30}?(?:要|请)?用|别用.{1,30}?用`), 0.7},
		{lazyre.New(`总是|始终|一律|每次都|务必|永远不要|绝不|绝对不要|千万不要|从不|不许|禁止|常に|必ず|絶対に`), 0.7},
		{lazyre.New(`优先(?:使用|用|采用)|更喜欢|偏好|倾向于|首选|推荐使用|を優先|の方が好き`), 0.65},
		{lazyre.New(`而不是|改用|换成|改成|代替|代わりに|ではなく`), 0.45},
		{lazyre.New(`^(?:请)?(?:不要|别|勿|不准)|しないで|使わないで`), 0.35},
	}
	conventionRE    = lazyre.New(`\b(?:we|our|us)\b|\b(?:this|the|our) (?:repo|repository|project|codebase|team|monorepo)\b|\bconventions?\b|\bstyle guide\b`)
	conventionCJKRE = lazyre.New(`我们|本项目|这个项目|该项目|项目里|项目中|仓库|团队|约定|规范|このプロジェクト|チーム|リポジトリ`)
	scopeHintRE     = lazyre.New("(?i)\\b(?:in|under|inside|within|for)\\s+[`'\"]?((?:\\./)?(?:[\\w.@-]+/)+[\\w.@-]*)[`'\"]?")
)

func extractCorrections(ws string, users []userMsg) []Candidate {
	var out []Candidate
	for _, u := range users {
		for _, s := range splitSentences(u.text) {
			kind, conf, ok := classifyCorrection(s)
			if !ok {
				continue
			}
			out = append(out, Candidate{
				Kind:       string(kind),
				Content:    tidySentence(s),
				ScopePath:  scopeHint(ws, s),
				Confidence: conf,
				Evidence:   Evidence{Steps: []int{u.step}, Source: SourceCorrection},
			})
		}
	}
	return out
}

func hasCJK(s string) bool {
	for _, r := range s {
		if isCJK(r) {
			return true
		}
	}
	return false
}

// classifyCorrection decides whether one sentence states a durable
// preference or convention.
func classifyCorrection(sentence string) (Kind, float64, bool) {
	s := strings.TrimSpace(sentence)
	if s == "" || len(s) > 400 {
		return "", 0, false
	}
	core := strings.TrimSpace(leadFillerRE.ReplaceAllString(s, ""))
	lower := strings.ToLower(strings.ReplaceAll(core, "’", "'"))
	cjk := hasCJK(core)
	if cjk {
		if utf8.RuneCountInString(core) < 4 || excludeCJK.MatchString(core) {
			return "", 0, false
		}
	} else if len(strings.Fields(core)) < 3 || excludeRE.MatchString(lower) {
		return "", 0, false
	}
	if strings.HasSuffix(core, "?") || strings.HasSuffix(core, "？") {
		if !requestQRE.MatchString(lower) {
			return "", 0, false
		}
	}
	conf, matched := 0.0, false
	for _, c := range enCues {
		if c.re.MatchString(lower) {
			conf, matched = c.conf, true
			break
		}
	}
	if cjk {
		for _, c := range cjkCues {
			if c.re.MatchString(core) && c.conf > conf {
				conf, matched = c.conf, true
				break
			}
		}
	}
	if !matched || !informative(core, lower, cjk) {
		return "", 0, false
	}
	kind := KindPreference
	if conventionRE.MatchString(lower) || conventionCJKRE.MatchString(core) {
		kind = KindConvention
	}
	return kind, conf, true
}

var (
	vagueWords = map[string]bool{
		"always": true, "never": true, "don": true, "dont": true, "do": true, "not": true, "stop": true,
		"avoid": true, "again": true, "those": true, "these": true, "instead": true, "prefer": true,
		"use": true, "thing": true, "things": true, "like": true, "way": true, "anymore": true, "ever": true,
		"now": true, "on": true, "future": true, "next": true, "time": true, "going": true, "forward": true,
		"here": true, "out": true, "make": true, "sure": true, "must": true, "need": true, "quit": true, "more": true,
	}
	cjkVagueRE = lazyre.New(`从现在开始|从现在起|从今以后|从今往后|以后|今后|下次|总是|始终|一律|每次都|务必|永远|绝不|绝对|千万|从不|不要|别|不许|禁止|请|这样|那样|这么做|那么做|这么|那么|这个|那个|它们|它|了|的|再|也|都|做|呢|吧|啊`)
)

// informative reports whether the sentence names something concrete beyond
// the cue itself ("Never do that again" carries nothing to remember).
func informative(core, lower string, cjk bool) bool {
	if cjk {
		rest := cjkVagueRE.ReplaceAllString(core, "")
		n := 0
		for _, r := range rest {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				n++
			}
		}
		if n >= 2 {
			return true
		}
	}
	for w := range tokenSet(lower) {
		if !vagueWords[w] {
			return true
		}
	}
	return false
}

// tidySentence drops conversational fillers, capitalises and terminates the
// sentence and caps its length.
func tidySentence(s string) string {
	s = strings.TrimSpace(leadFillerRE.ReplaceAllString(strings.TrimSpace(s), ""))
	if s == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(s)
	if r < utf8.RuneSelf && unicode.IsLower(r) {
		s = string(unicode.ToUpper(r)) + s[size:]
	}
	last, _ := utf8.DecodeLastRuneInString(s)
	switch {
	case isCJK(last):
		s += "。"
	case unicode.IsLetter(last) || unicode.IsDigit(last) || last == '`' || last == ')' || last == '"' || last == '\'':
		s += "."
	}
	return capBytes(s, 300)
}

func scopeHint(ws, s string) string {
	m := scopeHintRE.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	p := strings.TrimSuffix(m[1], "/")
	if strings.Count(p, "/") == 0 && !strings.HasPrefix(m[1], "./") && !strings.HasSuffix(m[1], "/") {
		return ""
	}
	return normScope(ws, p)
}

var (
	listMarkRE   = lazyre.New(`^(?:[-*•+]|\d{1,3}[.)])\s+`)
	logLineRE    = lazyre.New(`^(?:at |\$ |#|//|>|Traceback|[A-Za-z]:\\|/[\w./-]+:\d+)|^\s*\w+(?:Error|Exception):`)
	sentenceEnds = map[rune]bool{'。': true, '！': true, '？': true, '；': true}
)

// splitSentences splits user text into candidate sentences, skipping code
// fences, quotes, headings and pasted log lines.
func splitSentences(text string) []string {
	var out []string
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || t == "" || logLineRE.MatchString(t) {
			continue
		}
		t = listMarkRE.ReplaceAllString(t, "")
		out = append(out, splitLine(t)...)
	}
	return out
}

func splitLine(t string) []string {
	var out []string
	runes := []rune(t)
	start := 0
	inCode := false
	emit := func(end int) {
		if s := strings.TrimSpace(string(runes[start:end])); s != "" {
			out = append(out, s)
		}
		start = end
	}
	for i, r := range runes {
		switch {
		case r == '`':
			inCode = !inCode
		case inCode:
		case sentenceEnds[r]:
			emit(i + 1)
		case r == '.' || r == '!' || r == '?' || r == ';':
			next := i + 1
			if next >= len(runes) || unicode.IsSpace(runes[next]) {
				if r == '.' && isAbbrev(runes[start:i]) {
					continue
				}
				emit(next)
			}
		}
	}
	emit(len(runes))
	return out
}

// isAbbrev reports a sentence ending in e.g. / i.e. / etc.
func isAbbrev(before []rune) bool {
	s := strings.ToLower(string(before))
	for _, a := range []string{"e.g", "i.e", "etc", "vs", "cf"} {
		if strings.HasSuffix(s, a) {
			return true
		}
	}
	return false
}
