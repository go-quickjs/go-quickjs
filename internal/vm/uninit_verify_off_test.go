//go:build !quickjs_verify

package vm

// regTableAsMade is regTable before stacktop_check_test.go's checks were
// put before its handlers.
func regTableAsMade() [256]regHandler { return regTable }
