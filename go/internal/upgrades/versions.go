package upgrades

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var semverRe = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z.-]+))?(?:\+([0-9A-Za-z.-]+))?$`)

// Version represents a parsed SemVer 2.0.0 version matching backend/upgrades/versions.py.
type Version struct {
	Value string
	Major int
	Minor int
	Patch int
	Pre   []string
}

// ParseVersion validates and parses a SemVer string.
func ParseVersion(value string) (Version, error) {
	m := semverRe.FindStringSubmatch(value)
	if m == nil {
		return Version{}, errors.New("版本号不符合 SemVer")
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return Version{}, errors.New("版本号不符合 SemVer")
	}
	var pre []string
	if m[4] != "" {
		pre = strings.Split(m[4], ".")
		for _, part := range pre {
			if part == "" || (isASCIIAllDigits(part) && len(part) > 1 && strings.HasPrefix(part, "0")) {
				return Version{}, errors.New("预览版本号无效")
			}
		}
	}
	return Version{
		Value: value,
		Major: maj,
		Minor: min,
		Patch: pat,
		Pre:   pre,
	}, nil
}

func isASCIIAllDigits(s string) bool {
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

// Compare returns -1 if v < other, 0 if equal (ignoring build metadata), +1 if v > other.
func (v Version) Compare(other Version) int {
	if v.Major != other.Major {
		return cmpInt(v.Major, other.Major)
	}
	if v.Minor != other.Minor {
		return cmpInt(v.Minor, other.Minor)
	}
	if v.Patch != other.Patch {
		return cmpInt(v.Patch, other.Patch)
	}
	vHasPre := len(v.Pre) > 0
	oHasPre := len(other.Pre) > 0
	if !vHasPre && !oHasPre {
		return 0
	}
	if vHasPre && !oHasPre {
		return -1
	}
	if !vHasPre && oHasPre {
		return 1
	}
	limit := len(v.Pre)
	if len(other.Pre) < limit {
		limit = len(other.Pre)
	}
	for i := 0; i < limit; i++ {
		l, r := v.Pre[i], other.Pre[i]
		if l == r {
			continue
		}
		lDig, rDig := isASCIIAllDigits(l), isASCIIAllDigits(r)
		if lDig && rDig {
			li, _ := strconv.Atoi(l)
			ri, _ := strconv.Atoi(r)
			return cmpInt(li, ri)
		}
		if lDig != rDig {
			if lDig {
				return -1
			}
			return 1
		}
		if l < r {
			return -1
		}
		return 1
	}
	return cmpInt(len(v.Pre), len(other.Pre))
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// Compatible checks that every capability in current is within target[name] = {min, max}.
func Compatible(target map[string]any, current map[string]int) bool {
	if target == nil {
		return false
	}
	for name, ver := range current {
		rawLimits, ok := target[name]
		if !ok {
			return false
		}
		limits, ok := rawLimits.(map[string]any)
		if !ok {
			return false
		}
		minV, okMin := asStrictInt(limits["min"])
		maxV, okMax := asStrictInt(limits["max"])
		if !okMin || !okMax || ver < minV || ver > maxV {
			return false
		}
	}
	return true
}

// ReleaseOrderSpec describes a component release for multi-component upgrade ordering.
type ReleaseOrderSpec struct {
	Provides map[string]int
	Peers    map[string]map[string]any
}

// OrderResult describes a verified multi-component upgrade ordering or maintenance-all requirement.
type OrderResult struct {
	Order          []string `json:"order"`
	MaintenanceAll bool     `json:"maintenance_all"`
	Reason         string   `json:"reason,omitempty"`
}

// UpgradeOrder searches permutations of component names to find an online-compatible sequence,
// matching backend/upgrades/versions.py upgrade_order().
func UpgradeOrder(releases map[string]ReleaseOrderSpec, current map[string]map[string]int) OrderResult {
	names := make([]string, 0, len(releases))
	for name := range releases {
		names = append(names, name)
	}
	sort.Strings(names)

	var found []string
	var permute func(idx int, arr []string) bool
	permute = func(idx int, arr []string) bool {
		if idx == len(arr) {
			state := make(map[string]map[string]int, len(current))
			for k, v := range current {
				cp := make(map[string]int, len(v))
				for ck, cv := range v {
					cp[ck] = cv
				}
				state[k] = cp
			}
			valid := true
			for _, comp := range arr {
				rel := releases[comp]
				cp := make(map[string]int, len(rel.Provides))
				for ck, cv := range rel.Provides {
					cp[ck] = cv
				}
				state[comp] = cp
				for peer, capMap := range state {
					if peer == comp {
						continue
					}
					if req, ok := rel.Peers[peer]; ok && req != nil {
						if !Compatible(req, capMap) {
							valid = false
							break
						}
					}
				}
				if !valid {
					break
				}
			}
			if valid {
				found = append([]string(nil), arr...)
				return true
			}
			return false
		}
		for i := idx; i < len(arr); i++ {
			arr[idx], arr[i] = arr[i], arr[idx]
			if permute(idx+1, arr) {
				arr[idx], arr[i] = arr[i], arr[idx]
				return true
			}
			arr[idx], arr[i] = arr[i], arr[idx]
		}
		return false
	}

	if permute(0, append([]string(nil), names...)) {
		return OrderResult{Order: found, MaintenanceAll: false}
	}
	return OrderResult{
		Order:          names,
		MaintenanceAll: true,
		Reason:         "不存在可保持在线写入的兼容中间状态",
	}
}

func asStrictInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case int32:
		return int(x), true
	case uint:
		return int(x), true
	case uint64:
		return int(x), true
	case float64:
		// Guard against unexpected float64 from plain json.Unmarshal only if exact integer.
		if float64(int(x)) == x {
			return int(x), true
		}
		return 0, false
	case interface{ Int64() (int64, error) }:
		n, err := x.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

func formatVersionMismatch(got, want string) string {
	return fmt.Sprintf("version mismatch: got %s, want %s", got, want)
}
