//go:build !race

package paramrewrite

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hugalafutro/model-hotel/internal/util"
)

// This file is left out of race builds: the test is one goroutine timing pure
// string work, so the race detector has nothing to find, and instrumented it
// takes most of a minute. The plain test job runs it.

// TestParseProviderParamError_CostGrowsLinearly pins the parser's cost to the
// size of the error message. It runs on the request path against an upstream
// 400 body of up to 1 MiB, and a message repeating "messages[N].name" once cost
// a rescan of the rest of the message per repeat: 16 s of one core at 1 MiB.
// Each message repeats something one of the rules looks for, so every rule is
// fed its worst density. The bound is a ratio between two sizes, so it holds on
// a slow machine: sixteen times the message costs about sixteen times as long
// when linear, 256 times when quadratic. The line is drawn at 64, four times
// away from both. The machine is also a shared one, where other work can slow
// several runs in a row: the small size is the best of five runs, and the large
// size passes on the first of up to five runs that stays under the line.
func TestParseProviderParamError_CostGrowsLinearly(t *testing.T) {
	const limit = 64
	parse := func(unit string, size, runs int) time.Duration {
		msg, err := json.Marshal(strings.Repeat(unit, size/len(unit)))
		if err != nil {
			t.Fatal(err)
		}
		body := []byte(`{"error":{"message":` + string(msg) + `}}`)
		if util.ErrorEnvelopeMessage(body) == "" {
			t.Fatalf("%q: the body carries no error message, so no rule would run", unit)
		}
		best := time.Duration(1<<63 - 1)
		for range runs {
			start := time.Now()
			ParseProviderParamError(body)
			best = min(best, time.Since(start))
		}
		return best
	}
	for _, unit := range []string{
		"messages[0].name ",
		"messages[0].name: must be a string ",
		"invalid temperature: only 1 is allowed. ",
		"'reasoning_effort' does not support 'none'. Supported values are: 'low'; ",
		"'stop' 'n' 'seed' ",
		"'temperature';",
		"top_p ",
		"}, {",
		";",
	} {
		small := parse(unit, 64<<10, 5)
		large := parse(unit, 1<<20, 1)
		for try := 1; large > limit*small && try < 5; try++ {
			large = parse(unit, 1<<20, 1)
		}
		// Fatal, not Error: a quadratic parser takes seconds per run at 1 MiB.
		if large > limit*small {
			t.Fatalf("%q: 1 MiB took %v, 64 KiB took %v: more than %d times as long for 16 times the message", unit, large, small, limit)
		}
	}
}
