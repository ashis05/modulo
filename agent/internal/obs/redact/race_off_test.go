//go:build !race

package redact

const raceSlowdown = 1

// raceLoadSlack: see race_on_test.go.
const raceLoadSlack = 1
