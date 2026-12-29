package pixseek

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"

	"golang.org/x/text/unicode/norm"
)

/* ------------------------------------------------------------------ 配置 */

const (
	// TextDim 是文本特征哈希维度。
	TextDim = 128
	// TextEncoderID 是文本编码器指纹。
	TextEncoderID = "hash-ngram-128d-v1"
	// TextMaxChars 是描述 / 查询文字的长度上限。
	TextMaxChars = 512

	// 打分权重：余弦（对称）+ 覆盖率（非对称）。
	scoreCosineWeight   = 0.5
	scoreCoverageWeight = 0.5

	// 单字权重（双字恒为 1）；拉丁 3-gram 权重。
	unigramScale    = 0.6
	latinNgramScale = 0.45

	// latinGramPrefix 让拉丁 3-gram 不与真实词同槽，也让它不参与结果高亮。
	latinGramPrefix = "#"
)

// TextEncoderConfigV1 返回当前文本编码器参数快照。
func TextEncoderConfigV1() map[string]any {
	return map[string]any{
		"version":             1,
		"dim":                 TextDim,
		"cjkNgram":            []int{1, 2},
		"latinNgram":          3,
		"latinNgramMinLength": 4,
		"unigramScale":        unigramScale,
		"latinNgramScale":     latinNgramScale,
		"tf":                  "sublinear",
		"hash":                "signed-fnv1a",
		"stopwords":           "mini-v1",
		"score":               map[string]float64{"cosine": scoreCosineWeight, "coverage": scoreCoverageWeight},
	}
}

/* ---------------------------------------------------------------- 停用词 */

var cjkStopUnigram = map[string]bool{
	"的": true, "地": true, "得": true, "了": true, "着": true, "是": true, "在": true, "和": true,
	"与": true, "及": true, "或": true, "也": true, "就": true, "都": true, "而": true, "并": true,
	"被": true, "把": true, "让": true, "给": true, "对": true, "我": true, "你": true, "他": true,
	"她": true, "它": true, "们": true, "这": true, "那": true, "个": true, "些": true, "之": true,
	"为": true, "以": true, "于": true, "从": true, "到": true, "等": true, "啊": true, "吗": true,
	"呢": true, "吧": true, "嘛": true, "呀": true, "哦": true, "嗯": true,
}

var cjkStopBigram = map[string]bool{
	"一个": true, "一下": true, "这个": true, "那个": true, "我们": true, "你们": true, "他们": true,
	"可以": true, "因为": true, "所以": true, "但是": true, "如果": true, "已经": true, "还是": true,
	"就是": true, "不是": true, "没有": true, "什么": true, "怎么": true, "这些": true, "那些": true,
	"这样": true, "那样": true, "时候": true, "并且": true, "以及": true, "或者": true, "于是": true,
	"然后": true, "而且": true, "只是": true, "虽然": true, "然而": true, "不过": true, "其实": true,
	"一些": true, "有些": true, "一直": true, "一样": true,
}

var latinStop = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "in": true, "on": true, "at": true, "to": true,
	"for": true, "with": true, "and": true, "or": true, "but": true, "is": true, "are": true,
	"was": true, "were": true, "be": true, "been": true, "being": true, "it": true, "its": true,
	"this": true, "that": true, "these": true, "those": true, "as": true, "by": true,
	"from": true, "not": true, "no": true, "i": true, "you": true, "he": true, "she": true,
	"they": true, "we": true, "my": true, "your": true, "his": true, "her": true, "their": true,
	"our": true, "do": true, "does": true, "did": true, "can": true, "will": true, "would": true,
	"should": true, "could": true, "have": true, "has": true, "had": true, "if": true, "then": true,
	"than": true, "so": true, "such": true, "there": true, "here": true, "which": true, "who": true,
	"what": true, "when": true, "where": true, "into": true, "over": true, "under": true, "about": true,
	"up": true, "down": true, "out": true, "off": true, "all": true, "any": true, "each": true,
	"more": true,
}

/* ------------------------------------------------------------------ 工具 */

// fnv1a 是 32 位 FNV-1a。
//
// ⚠️ 迭代单位是 UTF-16 code unit（等同于 JS 的 charCodeAt），不是 rune。
// 非 BMP 字符（如 emoji）会被拆成代理对逐个参与，这样前后端算出的槽位才一致。
func fnv1a(text string) uint32 {
	units := utf16.Encode([]rune(text))
	hash := uint32(0x811c9dc5)
	for _, unit := range units {
		hash ^= uint32(unit)
		hash += (hash << 1) + (hash << 4) + (hash << 7) + (hash << 8) + (hash << 24)
	}
	return hash
}

// hex8 返回 8 位小写十六进制。
func hex8(value uint32) string {
	digits := "0123456789abcdef"
	out := make([]byte, 8)
	for index := 7; index >= 0; index-- {
		out[index] = digits[value&0xf]
		value >>= 4
	}
	return string(out)
}

// clamp01 把值限制在 [0, 1]。
func clamp01(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

/*
jsSpaceClass 对应 JS 正则 `\s` 的字符集（比 Go 的 `\s` 宽）。
*/
const jsSpaceClass = "[\\t\\n\\v\\f\\r \\x{00a0}\\x{1680}\\x{2000}-\\x{200a}\\x{2028}\\x{2029}\\x{202f}\\x{205f}\\x{3000}\\x{feff}]"

var (
	ctrlCharsRe = regexp.MustCompile("[\\x{0000}-\\x{001f}\\x{007f}]")
	allSpaceRe  = regexp.MustCompile(jsSpaceClass + "+")
	nbspCtrlRe  = regexp.MustCompile("[\\x{0000}-\\x{001f}\\x{007f}\\x{00a0}]")
	spacesRe    = regexp.MustCompile("[ \\t]+")
	nlSpacesRe  = regexp.MustCompile(" ?\\n ?")

	// runRe 是分词用的连续段：CJK 连续段，或拉丁字母 / 数字连续段。
	runRe = regexp.MustCompile("[\\x{3040}-\\x{30ff}\\x{3400}-\\x{4dbf}\\x{4e00}-\\x{9fff}" +
		"\\x{f900}-\\x{faff}\\x{ac00}-\\x{d7af}]+|[a-z0-9]+")
)

// sliceUTF16 按 UTF-16 code unit 截断，与 JS 的 `String.prototype.slice` 一致。
func sliceUTF16(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for index, char := range text {
		width := 1
		if char > 0xffff {
			width = 2
		}
		if count+width > limit {
			return text[:index]
		}
		count += width
	}
	return text
}

// NormalizeText 是向量化用的规范化：NFKC、控制字符转空格、空白折叠、按长度截断。
func NormalizeText(input string) string {
	out := norm.NFKC.String(input)
	out = ctrlCharsRe.ReplaceAllString(out, " ")
	out = allSpaceRe.ReplaceAllString(out, " ")
	out = strings.Trim(out, " \t\n\v\f\r\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
	return sliceUTF16(out, TextMaxChars)
}

// NormalizeDisplay 是落盘用的规范化：只压掉换行与控制字符、折叠空白和截断。
//
// 不做 NFKC，否则「，」「：」这类全角标点会被折成半角，用户在卡片上看到的
// 就不再是自己写的句子了。向量化时仍走 NormalizeText，显示形态不影响编码。
func NormalizeDisplay(input string) string {
	out := nbspCtrlRe.ReplaceAllString(input, " ")
	out = spacesRe.ReplaceAllString(out, " ")
	out = nlSpacesRe.ReplaceAllString(out, "\n")
	out = strings.Trim(out, " \t\n\v\f\r\u00a0")
	return sliceUTF16(out, TextMaxChars)
}

/* ---------------------------------------------------------------- 分词 */

// TextTerm 是一个带权重的特征词。
type TextTerm struct {
	Term   string  `json:"term"`
	Weight float64 `json:"weight"`
}

// termCounts 累积词频与权重尺度。
type termCounts struct {
	values map[string]*termRecord
	order  []string
}

type termRecord struct {
	count int
	scale float64
}

func newTermCounts() *termCounts {
	return &termCounts{values: make(map[string]*termRecord)}
}

func (c *termCounts) add(term string, scale float64) {
	if record, ok := c.values[term]; ok {
		record.count++
		return
	}
	c.values[term] = &termRecord{count: 1, scale: scale}
	c.order = append(c.order, term)
}

// isCJK 判断字符是否落在 CJK 区间。
func isCJK(char rune) bool {
	return (char >= 0x3040 && char <= 0x30ff) ||
		(char >= 0x3400 && char <= 0x4dbf) ||
		(char >= 0x4e00 && char <= 0x9fff) ||
		(char >= 0xf900 && char <= 0xfaff) ||
		(char >= 0xac00 && char <= 0xd7af)
}

// collectCJK 把 CJK 连续段切成单字 + 相邻双字。
func collectCJK(run string, counts *termCounts) {
	runes := []rune(run)
	for index, char := range runes {
		if !cjkStopUnigram[string(char)] {
			counts.add(string(char), unigramScale)
		}
		if index+1 < len(runes) {
			bigram := string(runes[index : index+2])
			if !cjkStopBigram[bigram] {
				counts.add(bigram, 1)
			}
		}
	}
}

// collectLatin 把拉丁连续段作为整词 + 词内 3-gram 收集。
func collectLatin(run string, counts *termCounts) {
	if !latinStop[run] {
		counts.add(run, 1)
	}
	if len(run) < 4 {
		// 词长不够时本身已足够区分，不再补 n-gram
		return
	}
	// 4 对应 latinNgramMinLength，3 对应 latinNgram；两者都是常量，这里直接写字面量
	for index := 0; index+3 <= len(run); index++ {
		counts.add(latinGramPrefix+run[index:index+3], latinNgramScale)
	}
}

// TermsOf 分词并给出每个词的权重（次线性词频）。
func TermsOf(input string) []TextTerm {
	normalized := NormalizeText(input)
	if normalized == "" {
		return nil
	}
	lower := strings.ToLower(normalized)
	counts := newTermCounts()
	for _, run := range runRe.FindAllString(lower, -1) {
		if run == "" {
			continue
		}
		if isCJK([]rune(run)[0]) {
			collectCJK(run, counts)
		} else {
			collectLatin(run, counts)
		}
	}

	terms := make([]TextTerm, 0, len(counts.order))
	for _, term := range counts.order {
		record := counts.values[term]
		terms = append(terms, TextTerm{
			Term:   term,
			Weight: record.scale * (1 + math.Log(float64(record.count))),
		})
	}
	sort.Slice(terms, func(i, j int) bool { return terms[i].Term < terms[j].Term })
	return terms
}

/* ---------------------------------------------------------------- 向量 */

// vectorOf 用有符号特征哈希把词投影到 TextDim 维。
func vectorOf(terms []TextTerm) []float64 {
	vector := make([]float64, TextDim)
	for _, item := range terms {
		slot := int(fnv1a(item.Term) % TextDim)
		sign := 1.0
		if fnv1a("\u0002"+item.Term)&1 != 0 {
			sign = -1
		}
		vector[slot] += sign * item.Weight
	}
	return vector
}

// TextInfo 是文本编码的完整结果。
type TextInfo struct {
	Empty      bool       `json:"empty"`
	Normalized string     `json:"normalized"`
	Terms      []TextTerm `json:"terms"`
	Unique     int        `json:"unique"`
	Norm       float64    `json:"norm"`
	Dim        int        `json:"dim"`
	Vector     []float64  `json:"-"`
	Base64     string     `json:"base64"`
}

// EncodeText 把文本编码成可入库的结果。
//
// Norm 是量化前的原始长度，检索时用来算「查询覆盖率」，所以索引条目必须
// 把它一起存下来；Vector 本身是 L2 单位向量。
func EncodeText(input string) TextInfo {
	normalized := NormalizeText(input)
	terms := TermsOf(normalized)
	raw := vectorOf(terms)
	norm := NormOfVector(raw)
	if len(terms) == 0 || norm == 0 {
		return TextInfo{
			Empty:      true,
			Normalized: normalized,
			Terms:      terms,
			Unique:     0,
			Norm:       0,
			Dim:        TextDim,
			Vector:     raw,
			Base64:     QuantizeVector(raw),
		}
	}
	unit := make([]float64, TextDim)
	for index := 0; index < TextDim; index++ {
		unit[index] = raw[index] / norm
	}
	return TextInfo{
		Empty:      false,
		Normalized: normalized,
		Terms:      terms,
		Unique:     len(terms),
		Norm:       norm,
		Dim:        TextDim,
		Vector:     unit,
		Base64:     QuantizeVector(unit),
	}
}

// TextSignature 只跟编码器与文本有关，改文件名 / 换图片内容都不会让它失效。
func TextSignature(input string) string {
	normalized := NormalizeText(input)
	if normalized == "" {
		return TextEncoderID + "#empty#0"
	}
	return TextEncoderID + "#" + hex8(fnv1a(normalized)) + "#" + itoa(len([]rune(normalized)))
}

// itoa 是 strconv.Itoa 的短别名，避免在下标密集的代码里额外引入依赖。
func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 12)
	for value > 0 {
		digits = append(digits, byte('0'+value%10))
		value /= 10
	}
	for left, right := 0, len(digits)-1; left < right; left, right = left+1, right-1 {
		digits[left], digits[right] = digits[right], digits[left]
	}
	return string(digits)
}

// ScoreTextPair 计算「余弦 + 查询覆盖率」的综合打分。
//
// 两边都是单位向量时原始点积 = cos × |q| × |d|，覆盖率 = 原始点积 / |q|²，
// 即「查询里有多少权重在描述里出现了」，短查询落在长描述里仍能拿满分。
func ScoreTextPair(cos, queryNorm, docNorm float64) (coverage, score float64) {
	if queryNorm > 0 && docNorm > 0 {
		coverage = clamp01((cos * docNorm) / queryNorm)
	}
	score = scoreCosineWeight*cos + scoreCoverageWeight*coverage
	return coverage, score
}

// MatchedTerms 从查询词里挑出在描述中出现的那些，供结果高亮。
//
// 只保留长度 ≥ 2 的词，拉丁 3-gram 不参与高亮（它们带 `#` 前缀）。
func MatchedTerms(queryTerms []TextTerm, description string) []string {
	haystack := strings.ToLower(NormalizeText(description))
	if haystack == "" {
		return nil
	}
	found := make(map[string]bool)
	for _, item := range queryTerms {
		if len([]rune(item.Term)) < 2 {
			continue
		}
		if strings.HasPrefix(item.Term, latinGramPrefix) {
			continue
		}
		if strings.Contains(haystack, item.Term) {
			found[item.Term] = true
		}
	}
	out := make([]string, 0, len(found))
	for term := range found {
		out = append(out, term)
	}
	sort.Slice(out, func(i, j int) bool {
		li, lj := len([]rune(out[i])), len([]rune(out[j]))
		if li != lj {
			return li > lj
		}
		return out[i] < out[j]
	})
	if len(out) > 12 {
		out = out[:12]
	}
	return out
}
