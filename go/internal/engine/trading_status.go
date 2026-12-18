package engine

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"golang.org/x/text/unicode/norm"
)

const (
	SSEStatusURL    = "https://www.sse.com.cn/disclosure/dealinstruc/suspension/stock/"
	CNInfoNoticeURL = "https://www.cninfo.com.cn/new/disclosure"
)

var (
	NoticeKeywordRe = regexp.MustCompile(`(停复牌|停牌|复牌|暂停交易|恢复交易)`)
	reWhitespace    = regexp.MustCompile(`\s+`)
	reSentenceSplit = regexp.MustCompile(`[。；;\n]`)
	reSixDigits     = regexp.MustCompile(`^\d{6}$`)
	reSameDayNotice = regexp.MustCompile(`^(?:关于)?(?:本公司|公司)?(?:股票|证券|A股|基金)(?:当日|今日)临时停牌(?:的)?(?:公告|通知)$`)
	reDeclaration   = regexp.MustCompile(
		`(?P<subject>(?:本?公司(?:的)?(?:A股股票|股票|证券|基金|A股)(?:交易)?|本基金)` +
			`(?:停复牌(?:起始日|安排):)?|(?:并|,))` +
			`(?:将)?(?:自|于|从)?(?P<year>\d{4})年(?P<month>\d{1,2})月(?P<day>\d{1,2})日` +
			`(?:\([^)]{1,12}\))?(?P<period>上午|下午)?` +
			`(?:(?P<clock>\d{1,2}:\d{2})|(?:开市|开盘)(?:时)?)?(?:起)?` +
			`(?P<verb>(?:开始|再次|连续|继续|临时)?停牌|复牌|暂停交易|恢复交易)` +
			`(?P<one_day>(?:一|1)(?:个交易)?天)?`,
	)
)

// TradingStatusEvent matches event dicts produced by backend/trading_status.py.
type TradingStatusEvent struct {
	Status      string `json:"status"`
	EffectiveAt string `json:"effective_at"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	NoticeKey   string `json:"notice_key,omitempty"`
	URL         string `json:"url,omitempty"`
	Source      string `json:"source,omitempty"`
	Title       string `json:"title,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
	FetchedAt   string `json:"fetched_at,omitempty"`
}

func formatAt(day time.Time, hour, minute int) string {
	t := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, core.ShanghaiTZ)
	return core.TimestampSec(t)
}

func hasSymbolCode(body, symbol string) bool {
	prefixes := []string{"证券代码", "股票代码", "基金代码"}
	for _, p := range prefixes {
		idx := 0
		for {
			pos := strings.Index(body[idx:], p)
			if pos < 0 {
				break
			}
			rest := body[idx+pos+len(p):]
			if strings.HasPrefix(rest, ":") {
				rest = rest[1:]
			} else if strings.HasPrefix(rest, "：") {
				rest = rest[len("："):]
			}
			if strings.HasPrefix(rest, symbol) {
				after := rest[len(symbol):]
				if len(after) == 0 || after[0] < '0' || after[0] > '9' {
					return true
				}
			}
			idx += pos + len(p)
		}
	}
	return false
}

// DocumentEvents extracts dated suspension/resumption events from an official announcement body.
func DocumentEvents(symbol, rawBody string) []TradingStatusEvent {
	body := reWhitespace.ReplaceAllString(norm.NFKC.String(rawBody), "")
	if !hasSymbolCode(body, symbol) {
		return []TradingStatusEvent{}
	}

	idxSubject := reDeclaration.SubexpIndex("subject")
	idxYear := reDeclaration.SubexpIndex("year")
	idxMonth := reDeclaration.SubexpIndex("month")
	idxDay := reDeclaration.SubexpIndex("day")
	idxPeriod := reDeclaration.SubexpIndex("period")
	idxClock := reDeclaration.SubexpIndex("clock")
	idxVerb := reDeclaration.SubexpIndex("verb")
	idxOneDay := reDeclaration.SubexpIndex("one_day")

	type evKey struct{ eff, status string }
	order := make([]evKey, 0)
	byKey := make(map[evKey]TradingStatusEvent)

	for _, sentence := range reSentenceSplit.Split(body, -1) {
		matchedSubject := false
		for _, m := range reDeclaration.FindAllStringSubmatch(sentence, -1) {
			subj := m[idxSubject]
			hasExplicit := strings.HasPrefix(subj, "公司") || strings.HasPrefix(subj, "本公司") || strings.HasPrefix(subj, "本基金")
			if !hasExplicit && !matchedSubject {
				continue
			}
			yr, _ := strconv.Atoi(m[idxYear])
			mo, _ := strconv.Atoi(m[idxMonth])
			dy, _ := strconv.Atoi(m[idxDay])
			day := time.Date(yr, time.Month(mo), dy, 0, 0, 0, 0, core.ShanghaiTZ)
			if day.Year() != yr || int(day.Month()) != mo || day.Day() != dy {
				continue
			}
			pm := m[idxPeriod] == "下午"
			hour, minute := 9, 30
			if pm {
				hour, minute = 13, 0
			}
			if clk := m[idxClock]; clk != "" {
				parts := strings.Split(clk, ":")
				h, err1 := strconv.Atoi(parts[0])
				mn, err2 := strconv.Atoi(parts[1])
				if err1 != nil || err2 != nil || h < 0 || h > 23 || mn < 0 || mn > 59 {
					continue
				}
				if pm && h < 12 {
					h += 12
				}
				hour, minute = h, mn
			}
			matchedSubject = true
			verb := m[idxVerb]
			status := "suspended"
			if verb == "复牌" || verb == "恢复交易" {
				status = "active"
			}
			eff := formatAt(day, hour, minute)
			ev := TradingStatusEvent{Status: status, EffectiveAt: eff}
			if status == "suspended" && (m[idxOneDay] != "" || strings.Contains(verb, "临时")) {
				ev.ExpiresAt = formatAt(day.AddDate(0, 0, 1), 0, 0)
			}
			k := evKey{eff: eff, status: status}
			if _, exists := byKey[k]; !exists {
				order = append(order, k)
			}
			byKey[k] = ev
		}
	}

	out := make([]TradingStatusEvent, 0, len(order))
	for _, k := range order {
		out = append(out, byKey[k])
	}
	return out
}

// NoticeRow represents an announcement entry returned by the CNINFO collector.
type NoticeRow struct {
	Code          string
	PublishedRaw  string
	AttachmentURL string
	TradingEvents []TradingStatusEvent
}

// NoticeEvents normalizes events from a CNINFO disclosure row.
func NoticeEvents(row NoticeRow, symbol, title, noticeURL string, at time.Time) []TradingStatusEvent {
	padded := row.Code
	for len(padded) < 6 && padded != "" {
		padded = "0" + padded
	}
	if padded != symbol {
		return []TradingStatusEvent{}
	}
	published, err := core.ParseISO8601(row.PublishedRaw, core.ShanghaiTZ)
	if err != nil {
		return []TradingStatusEvent{}
	}
	published = published.In(core.ShanghaiTZ)
	atLocal := at.In(core.ShanghaiTZ)
	if published.After(atLocal) || published.Before(atLocal.AddDate(0, 0, -31)) {
		return []TradingStatusEvent{}
	}
	srcURL := noticeURL
	if row.AttachmentURL != "" {
		srcURL = row.AttachmentURL
	}
	parsed := row.TradingEvents
	if len(parsed) == 0 && reSameDayNotice.MatchString(reWhitespace.ReplaceAllString(title, "")) && published.Hour() < 15 {
		eff := formatAt(published, 9, 30)
		pubStr := core.TimestampSec(published)
		if pubStr > eff {
			eff = pubStr
		}
		parsed = []TradingStatusEvent{{
			Status:      "suspended",
			EffectiveAt: eff,
			ExpiresAt:   formatAt(published.AddDate(0, 0, 1), 0, 0),
		}}
	}
	pubISO := core.TimestampSec(published)
	out := make([]TradingStatusEvent, 0, len(parsed))
	for _, ev := range parsed {
		ev.NoticeKey = noticeURL
		ev.URL = srcURL
		ev.Title = title
		ev.PublishedAt = pubISO
		out = append(out, ev)
	}
	return out
}

// SSERow represents a suspension entry from the SSE SOA endpoint.
type SSERow struct {
	StartStopDate string `json:"startStopDate"`
	EndStopDate   string `json:"endStopDate"`
	ProductCode   string `json:"productCode"`
	Type          string `json:"type"`
	ControlType   string `json:"controlType"`
	StopTime      string `json:"stopTime"`
	EndStopReason string `json:"endStopReason"`
}

// SSEEvents converts an SSE suspension row into dated TradingStatusEvents.
func SSEEvents(row SSERow, nextSession func(day string) string) []TradingStatusEvent {
	if !reSixDigits.MatchString(row.ProductCode) || (row.Type != "LXTP" && row.Type != "LSTP") || row.ControlType != "TR" {
		return []TradingStatusEvent{}
	}
	first, err := time.ParseInLocation("2006-01-02", row.StartStopDate, core.ShanghaiTZ)
	if err != nil {
		return []TradingStatusEvent{}
	}
	var last *time.Time
	if row.EndStopDate != "" {
		l, err := time.ParseInLocation("2006-01-02", row.EndStopDate, core.ShanghaiTZ)
		if err != nil || l.Before(first) {
			return []TradingStatusEvent{}
		}
		last = &l
	}
	base := TradingStatusEvent{
		NoticeKey: fmt.Sprintf("sse:%s:%s:%s", row.ProductCode, row.StartStopDate, row.Type),
		URL:       SSEStatusURL,
		Source:    "sse",
		Title:     "上海证券交易所停复牌记录",
	}
	startH, startM := 9, 30
	if row.StopTime == "PM" {
		startH, startM = 13, 0
	}
	halt := base
	halt.Status = "suspended"
	halt.EffectiveAt = formatAt(first, startH, startM)

	reopen := ""
	endDay := first
	if last != nil {
		endDay = *last
	}
	if row.Type == "LSTP" {
		switch row.StopTime {
		case "930":
			reopen = formatAt(first, 10, 30)
		case "AM":
			reopen = formatAt(first, 13, 0)
		case "WH":
			if nextSession != nil {
				if after := nextSession(endDay.Format("2006-01-02")); after != "" {
					if d, err := time.ParseInLocation("2006-01-02", after, core.ShanghaiTZ); err == nil {
						reopen = formatAt(d, 9, 30)
					}
				}
			}
		}
		if reopen != "" {
			halt.ExpiresAt = reopen
		} else {
			halt.ExpiresAt = formatAt(endDay.AddDate(0, 0, 1), 0, 0)
		}
	} else if last != nil {
		if nextSession != nil {
			if after := nextSession(last.Format("2006-01-02")); after != "" {
				if d, err := time.ParseInLocation("2006-01-02", after, core.ShanghaiTZ); err == nil {
					reopen = formatAt(d, 9, 30)
				}
			}
		}
		if reopen != "" {
			halt.ExpiresAt = reopen
		} else {
			halt.ExpiresAt = formatAt(last.AddDate(0, 0, 1), 0, 0)
		}
	}

	events := []TradingStatusEvent{halt}
	delisting := strings.Contains(row.EndStopReason, "摘牌") ||
		strings.Contains(row.EndStopReason, "终止上市") ||
		strings.Contains(row.EndStopReason, "退市")
	if reopen != "" && !delisting {
		act := base
		act.Status = "active"
		act.EffectiveAt = reopen
		events = append(events, act)
	}
	return events
}

// SelectedEvent picks the latest effective trading status event after manual review.
func SelectedEvent(events []TradingStatusEvent, manualReviewedAt string, at time.Time) *TradingStatusEvent {
	point := core.TimestampSec(at)
	var best *TradingStatusEvent
	for i := range events {
		row := events[i]
		if row.EffectiveAt > point || row.PublishedAt > point {
			continue
		}
		latest := row.EffectiveAt
		if row.PublishedAt > latest {
			latest = row.PublishedAt
		}
		if latest <= manualReviewedAt {
			continue
		}
		if best == nil || eventGreater(row, *best) {
			cp := row
			best = &cp
		}
	}
	return best
}

func eventGreater(a, b TradingStatusEvent) bool {
	if a.EffectiveAt != b.EffectiveAt {
		return a.EffectiveAt > b.EffectiveAt
	}
	aSusp, bSusp := a.Status == "suspended", b.Status == "suspended"
	if aSusp != bSusp {
		return aSusp
	}
	aSSE, bSSE := a.Source == "sse", b.Source == "sse"
	if aSSE != bSSE {
		return aSSE
	}
	return a.PublishedAt > b.PublishedAt
}

// CurrentStatus computes effective trading status at time at.
func CurrentStatus(status string, events []TradingStatusEvent, manualReviewedAt string, at time.Time) (string, *TradingStatusEvent) {
	if status == "delisted" {
		return status, nil
	}
	ev := SelectedEvent(events, manualReviewedAt, at)
	if ev == nil {
		return status, nil
	}
	if ev.ExpiresAt != "" && ev.ExpiresAt <= core.TimestampSec(at) {
		return "unknown", ev
	}
	return ev.Status, ev
}

// ScheduledHalt returns the earliest scheduled suspension later on the same day.
func ScheduledHalt(events []TradingStatusEvent, at time.Time) *TradingStatusEvent {
	if len(events) == 0 {
		return nil
	}
	point := core.TimestampSec(at)
	day := point[:10]
	var earliest *TradingStatusEvent
	for i := range events {
		row := events[i]
		if row.Status != "suspended" || row.PublishedAt > point || !(point < row.EffectiveAt) {
			continue
		}
		if len(row.EffectiveAt) < 10 || row.EffectiveAt[:10] != day {
			continue
		}
		if earliest == nil || row.EffectiveAt < earliest.EffectiveAt {
			cp := row
			earliest = &cp
		}
	}
	return earliest
}
