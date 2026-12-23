//go:build race

package redact

// raceSlowdown relaxes the time and allocation assertions: the race detector
// makes code several times slower and bigger. Normal runs keep factor 1.
const raceSlowdown = 10

// raceLoadSlack widens only the per-line time bound in the at-the-cap test: with
// -race the line takes about 37 ms on an idle laptop against a 50 ms bound, and
// `make test-int` runs many packages at once. A real blow-up is far above 100 ms.
const raceLoadSlack = 2
