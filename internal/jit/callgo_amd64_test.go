//go:build quickjs_jit && !android && !ios && (linux || windows) && amd64

package jit

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// callGoProgram is native code that calls Go n times through callGo, adding
// each call's GoStatus to Ret, and returns.
func callGoProgram(n int) ([]byte, error) {
	a := &amd64.Asm{}
	a.MovImm(amd64.RAX, 0)
	a.Store(amd64.RDI, abi.OffRet, amd64.RAX)
	for range n {
		back := a.NewLabel()
		a.LeaLabel(amd64.RAX, back)
		a.Store(amd64.RDI, abi.OffGoResume, amd64.RAX)
		a.MovImm(amd64.RAX, CallGo())
		a.JmpReg(amd64.RAX)
		a.Bind(back)
		a.Load(amd64.RAX, amd64.RDI, abi.OffRet)
		a.Load(amd64.RCX, amd64.RDI, abi.OffGoStatus)
		a.Op(amd64.Add, amd64.RAX, amd64.RCX, true)
		a.Store(amd64.RDI, abi.OffRet, amd64.RAX)
	}
	a.Ret()
	return a.Finish()
}

// storeRefProgram is native code that moves storeRefPairs pointers, each
// from the word whose address is GoArgs[2k+1].Num to the one at
// GoArgs[2k].Num, through storeRef, clearing the first, and returns; raw,
// it stores them itself, as no code may while the collector marks.
func storeRefProgram(raw bool) ([]byte, error) {
	a := &amd64.Asm{}
	store := func() {
		if raw {
			a.Store(amd64.RAX, 0, amd64.RCX)
			return
		}
		back := a.NewLabel()
		a.LeaLabel(amd64.R11, back)
		a.MovImm(amd64.R10, StoreRef())
		a.JmpReg(amd64.R10)
		a.Bind(back)
	}
	for k := range int32(storeRefPairs) {
		dst, src := abi.OffGoArgs+32*k, abi.OffGoArgs+32*k+16
		a.Load(amd64.R8, amd64.RDI, src)
		a.Load(amd64.RCX, amd64.R8, 0)
		a.Load(amd64.RAX, amd64.RDI, dst)
		store()
		a.Load(amd64.RAX, amd64.RDI, src)
		a.MovImm(amd64.RCX, 0)
		store()
	}
	a.Ret()
	return a.Finish()
}

// roomGPRs and X0 to X14, roomRegs in all, are the registers StackRoom keeps
// but the context's.
var (
	roomGPRs = []amd64.Reg{amd64.RAX, amd64.RCX, amd64.RDX, amd64.RBX, amd64.RSI, amd64.R8, amd64.R9, amd64.R10, amd64.R12, amd64.R13, amd64.R15}
	roomRegs = len(roomGPRs) + 15
)

// roomProgram is native code that loads the roomRegs registers from the words
// at GoArgs[0].Num, asks StackRoom for slot 1000, and stores them in the words
// after those, 1 in Ret first where there was no more.
func roomProgram() ([]byte, error) {
	a := &amd64.Asm{}
	again, fail := a.NewLabel(), a.NewLabel()
	a.LeaLabel(amd64.RAX, fail)
	a.Store(amd64.RDI, abi.OffExitBack, amd64.RAX)
	a.Load(amd64.R11, amd64.RDI, abi.OffGoArgs)
	for i := range 15 {
		a.LoadSD(amd64.XReg(i), amd64.R11, int32(8*(len(roomGPRs)+i)))
	}
	// RAX says where to go on and RCX goes to the routine: neither holds a word.
	for i, r := range roomGPRs[2:] {
		a.Load(r, amd64.R11, int32(8*(2+i)))
	}
	a.MovImm(amd64.R11, 1000)
	a.LeaLabel(amd64.RAX, again)
	a.MovImm(amd64.RCX, StackRoom())
	a.JmpReg(amd64.RCX)
	a.Bind(fail)
	a.MovImm(amd64.R11, 1)
	a.Store(amd64.RDI, abi.OffRet, amd64.R11)
	a.Bind(again)
	a.Load(amd64.R11, amd64.RDI, abi.OffGoArgs)
	for i, r := range roomGPRs[2:] {
		a.Store(amd64.R11, int32(8*(roomRegs+2+i)), r)
	}
	for i := range 15 {
		a.StoreSD(amd64.R11, int32(8*(roomRegs+len(roomGPRs)+i)), amd64.XReg(i))
	}
	// Given back too, though the code has no use for them.
	a.LeaLabel(amd64.R8, again)
	a.MovImm(amd64.R9, StackRoom())
	a.Op(amd64.Sub, amd64.RAX, amd64.R8, true)
	a.Op(amd64.Sub, amd64.RCX, amd64.R9, true)
	a.Store(amd64.R11, int32(8*roomRegs), amd64.RAX)
	a.Store(amd64.R11, int32(8*(roomRegs+1)), amd64.RCX)
	a.Ret()
	return a.Finish()
}

// junkProgram is native code that fills those registers with junk.
func junkProgram() ([]byte, error) {
	a := &amd64.Asm{}
	for _, r := range roomGPRs {
		a.MovImm(r, 0x7ff5a5a5a5a5a5a5)
	}
	for i := range 15 {
		a.MovQToX(amd64.XReg(i), amd64.RAX)
	}
	a.Ret()
	return a.Finish()
}
