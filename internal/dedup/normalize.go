package dedup

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// ParsedChannel holds the conservatively normalized representation of a live channel name.
type ParsedChannel struct {
	Lang      string              // normalized country/language prefix (e.g. "it", "uk"), or ""
	CanonName string              // normalized channel identity, or "" if empty/separator
	Quality   catalog.QualityTier // detected resolution tier
}

// CanonKey formats the canonical grouping key according to mergeQualities.
func (p ParsedChannel) CanonKey(mergeQualities bool) string {
	if p.CanonName == "" {
		return ""
	}
	if mergeQualities {
		return p.Lang + "|" + p.CanonName
	}
	return p.Lang + "|" + p.CanonName + "|" + string(p.Quality)
}

var countryCodes = map[string]string{
	"it": "it", "ita": "it",
	"uk": "uk", "gb": "uk", "gbr": "uk",
	"us": "us", "usa": "us",
	"en": "en", "eng": "en",
	"de": "de", "ger": "de", "deu": "de",
	"fr": "fr", "fra": "fr",
	"es": "es", "esp": "es",
	"pt": "pt", "por": "pt",
	"nl": "nl", "nld": "nl",
	"be": "be",
	"ch": "ch", "sui": "ch",
	"at": "at", "aut": "at",
	"pl": "pl", "pol": "pl",
	"ro": "ro", "rou": "ro",
	"tr": "tr", "tur": "tr",
	"ar": "ar", "ara": "ar",
	"al": "al", "alb": "al",
	"gr": "gr", "gre": "gr", "ell": "gr",
	"ru": "ru", "rus": "ru",
	"ua": "ua", "ukr": "ua",
	"hr": "hr", "hrv": "hr",
	"rs": "rs", "srb": "rs",
	"bg": "bg", "bul": "bg",
	"cz": "cz", "cze": "cz",
	"hu": "hu", "hun": "hu",
	"se": "se", "swe": "se",
	"no": "no", "nor": "no",
	"dk": "dk", "dan": "dk",
	"fi": "fi", "fin": "fi",
	"br": "br", "bra": "br",
	"ca": "ca", "can": "ca",
	"au": "au", "aus": "au",
	"in": "in", "ind": "in",
	"lat": "lat", "latam": "lat",
	"int": "int",
}

var codecAndTransportTokens = map[string]bool{
	"hevc":  true,
	"h265":  true,
	"h.265": true,
	"h264":  true,
	"h.264": true,
	"raw":   true,
	"50fps": true,
	"60fps": true,
	"25fps": true,
	"hdr":   true,
	"vip":   true,
	"low":   true,
	"fast":  true,
	"hls":   true,
}

var mirrorWords = map[string]bool{
	"backup": true,
	"bkp":    true,
	"bk":     true,
	"mirror": true,
	"alt":    true,
	"feed":   true,
	"main":   true,
	"server": true,
	"srv":    true,
}

var mirrorPrefixes = []string{
	"backup", "mirror", "server", "feed", "main", "bkp", "srv", "alt", "bk",
}

// ParseChannel conservatively normalizes a live channel name, extracting any leading
// language/country tag and quality tier while preserving bare numbers, timeshifts,
// and all distinctive words.
func ParseChannel(name string) ParsedChannel {
	s := strings.TrimSpace(name)
	if s == "" || isBannerLine(s) {
		return ParsedChannel{}
	}

	var (
		lang    string
		quality catalog.QualityTier
	)
	s, lang, quality = extractLeadingPrefixes(s)

	tokens := scanTokens(s)
	if len(tokens) == 0 {
		return ParsedChannel{Lang: lang, Quality: quality}
	}

	// Count how many non-noise tokens exist so mirror/S2 rules never strip the sole name token.
	coreEstimate := 0
	for _, tok := range tokens {
		if !isAlwaysNoise(tok) {
			coreEstimate++
		}
	}

	var kept []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]

		// Multi-word quality: "FULL HD".
		if tok.text == "full" && i+1 < len(tokens) && tokens[i+1].text == "hd" {
			quality = mergeDetectedQuality(quality, catalog.QualityFHD)
			i++
			continue
		}

		if q, ok := tokenQuality(tok.text); ok {
			quality = mergeDetectedQuality(quality, q)
			continue
		}

		// Explicit copy markers: #2, (2), [2].
		if tok.hashCopy || (tok.bracketed && isUnsignedDigits(tok.text)) {
			continue
		}

		if codecAndTransportTokens[tok.text] {
			continue
		}

		if mirrorWords[tok.text] {
			// Also consume an immediately attached/adjacent copy index in the same segment
			// (e.g. "BKP 2", "Backup 1", "[Backup 1]") when another core token remains.
			if i+1 < len(tokens) && tokens[i+1].segID == tok.segID && isUnsignedDigits(tokens[i+1].text) {
				if len(kept) > 0 || hasCoreTokenAfter(tokens, i+2) {
					i++
				}
			}
			continue
		}

		if isMirrorWithDigits(tok.text) {
			continue
		}

		// Short server mirror tag like "S1", "S2" when accompanied by actual channel tokens.
		if isServerShortTag(tok.text) && (len(kept) > 0 || coreEstimate > 1) {
			continue
		}

		kept = append(kept, tok.text)
	}

	// Trim leading or trailing standalone "&" left over if noise appeared next to it.
	for len(kept) > 0 && kept[0] == "&" {
		kept = kept[1:]
	}
	for len(kept) > 0 && kept[len(kept)-1] == "&" {
		kept = kept[:len(kept)-1]
	}

	// Safety fallback: if a channel consists solely of whitelisted words (e.g. a channel
	// literally named "VIP" or "HD"), keep the raw non-copy tokens rather than emptying it.
	if len(kept) == 0 {
		for _, tok := range tokens {
			if !tok.hashCopy && !(tok.bracketed && isUnsignedDigits(tok.text)) && tok.text != "&" {
				kept = append(kept, tok.text)
			}
		}
	}

	return ParsedChannel{
		Lang:      lang,
		CanonName: strings.Join(kept, " "),
		Quality:   quality,
	}
}

func isBannerLine(s string) bool {
	for _, ch := range []string{"---", "===", "***", "###"} {
		if strings.HasPrefix(s, ch) && strings.HasSuffix(s, ch) {
			return true
		}
	}
	return false
}

func extractLeadingPrefixes(s string) (rest string, lang string, quality catalog.QualityTier) {
	rest = trimLeadingDecor(s)
	for rest != "" {
		// 1. Wrapped prefix at start: |XX|, [XX], (XX).
		if rest[0] == '|' || rest[0] == '[' || rest[0] == '(' {
			closeCh := byte('|')
			if rest[0] == '[' {
				closeCh = ']'
			} else if rest[0] == '(' {
				closeCh = ')'
			}
			end := strings.IndexByte(rest[1:], closeCh)
			if end > 0 && end <= 12 {
				inner := strings.ToLower(strings.TrimSpace(rest[1 : 1+end]))
				after := trimLeadingPrefixSep(rest[1+end+1:])
				if after != "" {
					if c, ok := countryCodes[inner]; ok && lang == "" {
						lang = c
						rest = after
						continue
					}
					if q, ok := tokenQuality(inner); ok {
						quality = mergeDetectedQuality(quality, q)
						rest = after
						continue
					}
					if inner == "full hd" || inner == "fullhd" {
						quality = mergeDetectedQuality(quality, catalog.QualityFHD)
						rest = after
						continue
					}
					if codecAndTransportTokens[inner] || mirrorWords[inner] || isMirrorWithDigits(inner) {
						rest = after
						continue
					}
				}
			}
		}

		// 2. Delimited prefix: "IT | ...", "IT: ...", "IT - ...".
		tok, afterTok := nextAlphaNumWord(rest)
		if tok == "" {
			break
		}
		sepRest, hasDelim := consumePrefixDelimiter(afterTok)
		if !hasDelim || sepRest == "" {
			break
		}
		lower := strings.ToLower(tok)
		if c, ok := countryCodes[lower]; ok && lang == "" {
			lang = c
			rest = sepRest
			continue
		}
		if q, ok := tokenQuality(lower); ok {
			quality = mergeDetectedQuality(quality, q)
			rest = sepRest
			continue
		}
		if codecAndTransportTokens[lower] || mirrorWords[lower] || isMirrorWithDigits(lower) {
			rest = sepRest
			continue
		}
		break
	}
	return rest, lang, quality
}

func trimLeadingDecor(s string) string {
	return strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '★' || r == '☆' || r == '•' || r == '●' || r == '◆'
	})
}

func trimLeadingPrefixSep(s string) string {
	return strings.TrimLeftFunc(s, func(r rune) bool {
		switch r {
		case '|', ':', '-', '–', '—', '★', '☆', '•', '●', '◆':
			return true
		}
		return unicode.IsSpace(r)
	})
}

func nextAlphaNumWord(s string) (word, rest string) {
	i := 0
	for i < len(s) {
		r, w := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '.' {
			break
		}
		i += w
	}
	return s[:i], s[i:]
}

func consumePrefixDelimiter(s string) (rest string, ok bool) {
	// Immediate '|' or ':' (e.g. "IT: Sky", "IT|Sky"), or spaces followed by '|', ':', '-', '–', '—' + space.
	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	hadSpace := len(trimmed) < len(s)
	if trimmed == "" {
		return "", false
	}
	r, w := utf8.DecodeRuneInString(trimmed)
	switch r {
	case '|', ':':
		return trimLeadingPrefixSep(trimmed[w:]), true
	case '-', '–', '—':
		if !hadSpace {
			return "", false // Do not split hyphenated names like "TV-8" or "E-Sport".
		}
		after := trimmed[w:]
		if after == "" {
			return "", false
		}
		rNext, _ := utf8.DecodeRuneInString(after)
		if !unicode.IsSpace(rNext) {
			return "", false
		}
		return trimLeadingPrefixSep(after), true
	default:
		return "", false
	}
}

type rawToken struct {
	text      string
	bracketed bool
	hashCopy  bool
	segID     int
}

func scanTokens(s string) []rawToken {
	var (
		out          []rawToken
		buf          strings.Builder
		bracketDepth int
		segID        int
	)
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		out = append(out, rawToken{
			text:      strings.ToLower(buf.String()),
			bracketed: bracketDepth > 0,
			segID:     segID,
		})
		buf.Reset()
	}

	i := 0
	for i < len(s) {
		// Recognize H.264 / H.265 before generic punctuation splitting.
		if buf.Len() == 0 && len(s)-i >= 5 && (s[i] == 'h' || s[i] == 'H') && s[i+1] == '.' && s[i+2] == '2' && s[i+3] == '6' && (s[i+4] == '4' || s[i+4] == '5') {
			endIdx := i + 5
			if endIdx == len(s) || !isWordRune(firstRune(s[endIdx:])) {
				out = append(out, rawToken{
					text:      strings.ToLower(s[i:endIdx]),
					bracketed: bracketDepth > 0,
					segID:     segID,
				})
				i = endIdx
				continue
			}
		}

		r, w := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '(' || r == '[':
			flush()
			bracketDepth++
			segID++
			i += w

		case r == ')' || r == ']':
			flush()
			if bracketDepth > 0 {
				bracketDepth--
			}
			segID++
			i += w

		case r == '|' || r == ':':
			flush()
			segID++
			i += w

		case r == '#':
			flush()
			digits, consumed := readDigits(s[i+w:])
			if digits != "" && (i+w+consumed == len(s) || !isWordRune(firstRune(s[i+w+consumed:]))) {
				out = append(out, rawToken{
					text:      digits,
					bracketed: bracketDepth > 0,
					hashCopy:  true,
					segID:     segID,
				})
				i += w + consumed
				continue
			}
			i += w

		case r == '+':
			digits, consumed := readDigits(s[i+w:])
			if digits != "" && (i+w+consumed == len(s) || !isWordRune(firstRune(s[i+w+consumed:]))) {
				// Timeshift like "+1", "+2", "+24" (even if attached like "Uno+1").
				flush()
				out = append(out, rawToken{
					text:      "+" + digits,
					bracketed: false, // Never treat timeshift (+1) as copy marker (1).
					segID:     segID,
				})
				i += w + consumed
				continue
			}
			// Trailing '+' on channel brand like "Canal+" or "Discovery+".
			if buf.Len() > 0 && (i+w == len(s) || !isWordRune(firstRune(s[i+w:]))) {
				buf.WriteByte('+')
				flush()
				i += w
				continue
			}
			flush()
			i += w

		case r == '&':
			flush()
			out = append(out, rawToken{
				text:      "&",
				bracketed: bracketDepth > 0,
				segID:     segID,
			})
			i += w

		case r == '.' && buf.Len() > 0 && isAllASCIIByteDigits(buf.String()):
			// Preserve numeric frequencies such as "102.5" in "RTL 102.5".
			digits, consumed := readDigits(s[i+w:])
			if digits != "" {
				buf.WriteByte('.')
				buf.WriteString(digits)
				i += w + consumed
				continue
			}
			flush()
			i += w

		case unicode.IsLetter(r) || unicode.IsNumber(r):
			buf.WriteRune(r)
			i += w

		default:
			flush()
			i += w
		}
	}
	flush()
	return out
}

func firstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

func readDigits(s string) (string, int) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i], i
}

func isUnsignedDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isAllASCIIByteDigits(s string) bool {
	return isUnsignedDigits(s)
}

func tokenQuality(tok string) (catalog.QualityTier, bool) {
	switch tok {
	case "4k", "uhd", "2160p":
		return catalog.Quality4K, true
	case "fhd", "fullhd", "1080p":
		return catalog.QualityFHD, true
	case "hd", "720p":
		return catalog.QualityHD, true
	case "sd", "480p", "lq":
		return catalog.QualitySD, true
	default:
		return catalog.QualityUnknown, false
	}
}

func mergeDetectedQuality(cur, next catalog.QualityTier) catalog.QualityTier {
	if cur == catalog.QualityUnknown {
		return next
	}
	if resolutionOrder(next) > resolutionOrder(cur) {
		return next
	}
	return cur
}

func resolutionOrder(q catalog.QualityTier) int {
	switch q {
	case catalog.Quality4K:
		return 4
	case catalog.QualityFHD:
		return 3
	case catalog.QualityHD:
		return 2
	case catalog.QualitySD:
		return 1
	default:
		return 0
	}
}

func isMirrorWithDigits(tok string) bool {
	for _, p := range mirrorPrefixes {
		if strings.HasPrefix(tok, p) && isUnsignedDigits(tok[len(p):]) {
			return true
		}
	}
	return false
}

func isServerShortTag(tok string) bool {
	return len(tok) >= 2 && len(tok) <= 3 && tok[0] == 's' && isUnsignedDigits(tok[1:])
}

func isAlwaysNoise(tok rawToken) bool {
	if _, ok := tokenQuality(tok.text); ok {
		return true
	}
	if tok.hashCopy || (tok.bracketed && isUnsignedDigits(tok.text)) {
		return true
	}
	if codecAndTransportTokens[tok.text] || mirrorWords[tok.text] || isMirrorWithDigits(tok.text) || tok.text == "&" {
		return true
	}
	return false
}

func hasCoreTokenAfter(tokens []rawToken, start int) bool {
	for j := start; j < len(tokens); j++ {
		if !isAlwaysNoise(tokens[j]) && !isServerShortTag(tokens[j].text) {
			return true
		}
	}
	return false
}
