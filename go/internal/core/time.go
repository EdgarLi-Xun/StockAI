package core

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// ShanghaiTZ matches backend/config.py TZ = timezone(timedelta(hours=8), "Asia/Shanghai").
var ShanghaiTZ = time.FixedZone("Asia/Shanghai", 8*3600)

// NowShanghai returns the current time in Asia/Shanghai.
func NowShanghai() time.Time {
	return time.Now().In(ShanghaiTZ)
}

// TimestampSec formats t (or NowShanghai when zero) as ISO-8601 seconds in Asia/Shanghai.
func TimestampSec(t time.Time) string {
	if t.IsZero() {
		t = NowShanghai()
	}
	return t.In(ShanghaiTZ).Format("2006-01-02T15:04:05-07:00")
}

// StampUTC formats t (or time.Now().UTC() when zero) as UTC microseconds matching Python stamp().
func StampUTC(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format("2006-01-02T15:04:05.000000+00:00")
}

// ParseISO8601 parses Python isoformat strings (seconds or fractional seconds, Z or ±HH:MM, or naive).
func ParseISO8601(raw string, defaultLoc *time.Location) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	if strings.HasSuffix(s, "Z") {
		s = s[:len(s)-1] + "+00:00"
	}
	layoutsWithTZ := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999-07:00",
		"2006-01-02T15:04:05-07:00",
		"2006-01-02 15:04:05.999999-07:00",
		"2006-01-02 15:04:05-07:00",
	}
	for _, layout := range layoutsWithTZ {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed, nil
		}
	}
	if defaultLoc == nil {
		defaultLoc = ShanghaiTZ
	}
	naiveLayouts := []string{
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range naiveLayouts {
		if parsed, err := time.ParseInLocation(layout, s, defaultLoc); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, errors.New("invalid ISO-8601 timestamp: " + raw)
}

var emailRe = regexp.MustCompile(`^[A-Za-z0-9.!#$%&'*+/=?^_` + "`" + `{|}~-]+@[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?\.[A-Za-z]{2,}$`)

// NormalizeEmail validates and normalizes an email address identically to backend/cloud/auth.py email_value().
func NormalizeEmail(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if len(v) == 0 || len(v) > 254 || !emailRe.MatchString(v) {
		return "", errors.New("请输入有效邮箱")
	}
	return v, nil
}
