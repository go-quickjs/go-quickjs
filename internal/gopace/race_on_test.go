//go:build race

package gopace

func init() { raceDetector = true }
