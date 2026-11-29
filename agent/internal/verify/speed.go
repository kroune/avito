package verify

import (
	"os"
	"strconv"
	"strings"
)

// Judge speed, measured against this machine.
//
// The judge's verdict history calibrates it. Two pairs straddle the threshold:
// solution 2-5 (C++, 1500 ms limit) cost 640-651 ms of local CPU on inputs
// that the judge answered both "Удачный взлом (TL)" and "Неудачный взлом", and
// solution 9-3 (Python, 2000 ms limit) cost 2797-2808 ms locally on inputs
// judged both ways. A straddle is an equality, not a bound: at the input where
// the verdict flips, the judge's run lands exactly on the limit, so
//
//	ratio = limit / local CPU
//
// which gives 1500/651 = 2.30 for C++ and 2000/2800 = 0.71 for Python. The
// judge's box is therefore roughly 2.3x slower than this machine on tight
// integer C++ and about 1.4x faster on CPython, which is why one uniform
// margin mispredicted both: it demanded 1.4x where 0.65x suffices for C++ and
// accepted 1.4x where Python needs 2.1x.
//
// Both numbers are relative to the machine that measured them. On other
// hardware, override them with HACK_JUDGE_RATIO, e.g. "cpp=1.8,py=0.6".
var judgeRatio = map[string]float64{
	"cpp": 2.30,
	"py":  0.71,
}

// SafetyFactor is how far past the judge's predicted limit a measurement must
// sit before a timeout counts as proven. The straddle shows the judge's own
// run-to-run noise decides the verdict at the threshold, so a proof needs
// distance from it, not just the right side of it.
const SafetyFactor = 1.5

// MarginFor returns the local CPU-to-limit ratio a timeout must reach for the
// same input to time out on the judge with room to spare. A language with no
// measurement falls back to the conservative uniform 1.4.
func MarginFor(lang string) float64 {
	r, ok := ratios()[normLang(lang)]
	if !ok || r <= 0 {
		return 1.4
	}
	return SafetyFactor / r
}

// PredictedJudgeMS converts a local CPU measurement into the judge's expected
// CPU time, for reporting.
func PredictedJudgeMS(lang string, localMS int64) int64 {
	r, ok := ratios()[normLang(lang)]
	if !ok || r <= 0 {
		return localMS
	}
	return int64(float64(localMS) * r)
}

func normLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "cpp", "c++", "cc", "cxx":
		return "cpp"
	case "py", "python", "python3":
		return "py"
	default:
		return strings.ToLower(strings.TrimSpace(lang))
	}
}

// ratios reads the override once per call; the map is tiny and this keeps the
// knob honest in tests.
func ratios() map[string]float64 {
	env := os.Getenv("HACK_JUDGE_RATIO")
	if env == "" {
		return judgeRatio
	}
	out := map[string]float64{}
	for k, v := range judgeRatio {
		out[k] = v
	}
	for _, part := range strings.Split(env, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f > 0 {
			out[normLang(k)] = f
		}
	}
	return out
}

// MinMarginFromEnv is the floor the CLI puts under the calibrated margin,
// HACK_MIN_MARGIN, default 0: the per-language calibration already carries a
// 1.5 safety factor, and a uniform 1.4 floor silently demanded more than twice
// the calibrated C++ margin, rejecting inputs the judge had accepted as TL
// (3-2 at a local margin of 1.26 against a calibrated 0.65).
func MinMarginFromEnv() float64 {
	if v := os.Getenv("HACK_MIN_MARGIN"); v != "" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f >= 0 {
			return f
		}
	}
	return 0
}
