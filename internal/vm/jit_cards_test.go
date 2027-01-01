//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

func init() {
	cardTiers = append(cardTiers, cardTier{"baseline code", func() Config {
		return Config{JIT: true, test: &testConfig{jit: jitTestConfig{baselineFirst: true, baselineOnly: true}}}.withNative(true)
	}, 1})
}
