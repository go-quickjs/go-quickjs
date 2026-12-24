//go:build race

package engine

// raceDetector says the race detector watches this binary, in which a loop
// over the engine's locks takes some hundred times as long.
const raceDetector = true
