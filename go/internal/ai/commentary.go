package ai

import (
	"errors"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var (
	reNumeric = regexp.MustCompile(`\p{Nd}|[零〇一二两三四五六七八九十百千万亿点]+(?:元|块钱|股|份|成)|百分之`)
	reStatus  = regexp.MustCompile(`停复牌|停牌|复牌|退市|摘牌|终止上市|暂停上市|特别处理|恢复交易|正常交易|正在交易|禁止交易|停止交易|中止交易|可正常买卖|交易已恢复|风险警示板`)

	guaranteeWords = []string{"保证盈利", "稳赚", "必涨", "保本保收益"}
)

// ValidateCommentary matches backend/ai.py validate_commentary() without relying on regex lookaround.
func ValidateCommentary(values []string) error {
	for _, value := range values {
		normalized := norm.NFKC.String(value)
		compact := compactWordChars(normalized)
		if reNumeric.MatchString(normalized) {
			return errors.New("数值、比例、数量与日期由程序展示")
		}
		for _, w := range guaranteeWords {
			if strings.Contains(compact, w) {
				return errors.New("模型输出含有收益保证表述")
			}
		}
		if reStatus.MatchString(compact) || containsStandaloneST(compact) {
			return errors.New("证券交易状态只由程序展示")
		}
	}
	return nil
}

func compactWordChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '_' {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// containsStandaloneST matches (?<![A-Za-z])ST(?![A-Za-z]) case-insensitively on compact runes.
func containsStandaloneST(s string) bool {
	runes := []rune(s)
	for i := 0; i+1 < len(runes); i++ {
		c0, c1 := unicode.ToUpper(runes[i]), unicode.ToUpper(runes[i+1])
		if c0 == 'S' && c1 == 'T' {
			leftOK := i == 0 || !isASCIILetter(runes[i-1])
			rightOK := i+2 == len(runes) || !isASCIILetter(runes[i+2])
			if leftOK && rightOK {
				return true
			}
		}
	}
	return false
}
