package proxypool

import (
	"sort"
	"strings"
)

// CoherenceWarning reports one locale/TZ-vs-proxy-geo mismatch (#341).
type CoherenceWarning struct {
	Field    string `json:"field"` // "timezone" or "locale"
	Got      string `json:"got"`
	Expected string `json:"expected"`
	Message  string `json:"message"`
}

// geoExpectation is the coarse locale/TZ we expect for a proxy egress region.
// We only carry a country-level geo tag (self-hosted, keyless — no maxmind
// DB), so the check is continent/locale-prefix coarse by necessity.
type geoExpectation struct {
	timezonePrefix string // e.g. "Europe/"
	localePrefix   string // e.g. "de"
}

// regionExpectations maps ISO-3166 alpha-2 regions to expected geo. Unknown
// regions are skipped (we never invent an expectation we can't defend).
var regionExpectations = map[string]geoExpectation{
	"DE": {"Europe/", "de"}, "AT": {"Europe/", "de"}, "CH": {"Europe/", "de"},
	"NL": {"Europe/", "nl"}, "BE": {"Europe/", "nl"},
	"FR": {"Europe/", "fr"}, "LU": {"Europe/", "fr"},
	"GB": {"Europe/", "en"}, "IE": {"Europe/", "en"},
	"ES": {"Europe/", "es"}, "PT": {"Europe/", "pt"}, "IT": {"Europe/", "it"},
	"PL": {"Europe/", "pl"}, "SE": {"Europe/", "sv"}, "NO": {"Europe/", "no"},
	"DK": {"Europe/", "da"}, "FI": {"Europe/", "fi"}, "CZ": {"Europe/", "cs"},
	"US": {"America/", "en"}, "CA": {"America/", "en"}, "MX": {"America/", "es"},
	"BR": {"America/", "pt"}, "AR": {"America/", "es"}, "CL": {"America/", "es"},
	"JP": {"Asia/", "ja"}, "KR": {"Asia/", "ko"}, "CN": {"Asia/", "zh"},
	"SG": {"Asia/", "en"}, "IN": {"Asia/", "en"}, "AU": {"Australia/", "en"},
	"NZ": {"Pacific/", "en"},
}

// CheckCoherence compares an identity's locale/timezone against the proxy
// egress region and returns any mismatches (#341 coherence validator). An
// empty region, locale, or timezone yields no warnings — we only flag what we
// can actually defend. Pure function; unit-tested.
func CheckCoherence(locale, timezone, region string) []CoherenceWarning {
	exp, ok := regionExpectations[strings.ToUpper(strings.TrimSpace(region))]
	if !ok {
		return nil
	}
	var out []CoherenceWarning
	tz := strings.TrimSpace(timezone)
	if tz != "" && !strings.HasPrefix(tz, exp.timezonePrefix) && tz != strings.TrimSuffix(exp.timezonePrefix, "/") {
		out = append(out, CoherenceWarning{
			Field:    "timezone",
			Got:      tz,
			Expected: exp.timezonePrefix + "*",
			Message:  "timezone " + tz + " is inconsistent with proxy region " + strings.ToUpper(region) + " (expected " + exp.timezonePrefix + "*)",
		})
	}
	loc := strings.TrimSpace(locale)
	if loc != "" {
		tag := loc
		if i := strings.IndexAny(tag, "-_"); i >= 0 {
			tag = tag[:i]
		}
		tag = strings.ToLower(tag)
		if tag != exp.localePrefix && !strings.HasPrefix(exp.localePrefix, tag) {
			out = append(out, CoherenceWarning{
				Field:    "locale",
				Got:      loc,
				Expected: exp.localePrefix + "*",
				Message:  "locale " + loc + " is inconsistent with proxy region " + strings.ToUpper(region) + " (expected " + exp.localePrefix + "*)",
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}
