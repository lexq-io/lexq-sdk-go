package lexq

import (
	"math"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The error codes that the retry table of the specification names. The client branches on these
// and no others, and a code wins over the status it came with.
const (
	codeKeyInUse      = "I-002"
	codeKeySpent      = "I-001"
	codeQuotaExceeded = "B-008"
	codeActionFailed  = "P-003"
)

// waitRange holds the bounds of a random wait. Being random, the wait keeps clients that failed at
// the same moment from trying again at the same moment.
type waitRange struct{ shortest, longest time.Duration }

func (r waitRange) draw() time.Duration { return r.shortest + rand.N(r.longest-r.shortest+1) }

func neverRetried(code string) bool {
	return code == codeKeySpent || code == codeQuotaExceeded || code == codeActionFailed
}

// mayHaveRun reports whether LexQ may have run the decision of a failed attempt: the attempt
// timed out, its connection failed, or it got a 502 or 504 whose code the retry table does not
// name. A call sends such an attempt again only once.
func mayHaveRun(failed Attempt) bool {
	if failed.Outcome != OutcomeResponse {
		return true
	}
	gateway := failed.Status == http.StatusBadGateway || failed.Status == http.StatusGatewayTimeout
	return gateway && failed.ErrorCode != codeKeyInUse && !neverRetried(failed.ErrorCode)
}

// retryWait returns how long to wait before the next attempt, or false when the failed attempt
// is not sent again. attempts counts the attempts so far, resent says whether the call has
// already used its one retry of an attempt that LexQ may have run, and retryAfter is the header
// of the answer.
func retryWait(failed Attempt, attempts int, resent bool, retryAfter string) (time.Duration, bool) {
	switch {
	case mayHaveRun(failed):
		return backoff[attempts-1].draw(), !resent
	case failed.ErrorCode == codeKeyInUse:
		return keyInUseWait.draw(), true
	case neverRetried(failed.ErrorCode):
		return 0, false
	case failed.Status == http.StatusServiceUnavailable:
		return backoff[attempts-1].draw(), true
	case failed.Status == http.StatusTooManyRequests:
		if wait, ok := readRetryAfter(retryAfter, time.Now()); ok {
			return wait, true
		}
		return rateLimitWait.draw(), true
	default:
		return 0, false
	}
}

// readRetryAfter returns the wait that a Retry-After value asks for, or false when the value is
// neither a whole number of seconds nor an HTTP date. A date in the past asks for no wait.
func readRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.Trim(value, " \t")
	if value != "" && digitsEnd(value, 0) == len(value) {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds > int64(math.MaxInt64/time.Second) {
			// Longer than any deadline.
			return math.MaxInt64, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	date, ok := readHTTPDate(value, now)
	if !ok {
		return 0, false
	}
	return max(0, date.Sub(now)), true
}

// The three forms of a date that RFC 9110 has a recipient accept: IMF-fixdate, such as Sun, 06
// Nov 1994 08:49:37 GMT, the form of RFC 850, such as Sunday, 06-Nov-94 08:49:37 GMT, and the
// form of asctime, such as Sun Nov  6 08:49:37 1994. [http.ParseTime] reads the three too, but it
// takes no leap second, and it reads a year of two digits by a rule other than RFC 9110's.
var httpDates = sync.OnceValue(func() []*regexp.Regexp {
	const (
		day   = `(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)`
		long  = `(?:Monday|Tuesday|Wednesday|Thursday|Friday|Saturday|Sunday)`
		month = `(?P<month>Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)`
		clock = `(?P<hour>[0-9]{2}):(?P<minute>[0-9]{2}):(?P<second>[0-9]{2})`
	)
	return []*regexp.Regexp{
		regexp.MustCompile(`^` + day + `, (?P<day>[0-9]{2}) ` + month + ` (?P<year>[0-9]{4}) ` + clock + ` GMT$`),
		regexp.MustCompile(`^` + long + `, (?P<day>[0-9]{2})-` + month + `-(?P<year>[0-9]{2}) ` + clock + ` GMT$`),
		regexp.MustCompile(`^` + day + ` ` + month + ` (?P<day>[0-9]{2}| [0-9]) ` + clock + ` (?P<year>[0-9]{4})$`),
	}
})

func readHTTPDate(value string, now time.Time) (time.Time, bool) {
	for _, form := range httpDates() {
		found := form.FindStringSubmatch(value)
		if found == nil {
			continue
		}
		number := func(part string) int {
			// The form allows only digits, or a space and a digit.
			n, _ := strconv.Atoi(strings.TrimSpace(found[form.SubexpIndex(part)]))
			return n
		}
		month := time.Month(strings.Index("JanFebMarAprMayJunJulAugSepOctNovDec", found[form.SubexpIndex("month")])/3 + 1)
		year, day, second := number("year"), number("day"), number("second")
		twoDigits := len(found[form.SubexpIndex("year")]) == 2
		if twoDigits {
			year += now.UTC().Year() / 100 * 100
		}
		if number("hour") > 23 || number("minute") > 59 || second > 60 {
			// 60 is a leap second.
			return time.Time{}, false
		}
		date := time.Date(year, month, day, number("hour"), number("minute"), 0, 0, time.UTC)
		if date.Day() != day {
			// The month has no such day.
			return time.Time{}, false
		}
		date = date.Add(time.Duration(second) * time.Second)
		if twoDigits && date.After(now.AddDate(50, 0, 0)) {
			// A date that appears to be more than 50 years ahead is in the most recent past year with
			// those two digits.
			date = date.AddDate(-100, 0, 0)
		}
		return date, true
	}
	return time.Time{}, false
}
