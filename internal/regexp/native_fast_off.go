//go:build !(quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)))

package regexp

type NativeFast struct{}

func (c *core) initNativeFast() {}

func (c *core) setNativeCode(bool, uintptr, int32) {}
