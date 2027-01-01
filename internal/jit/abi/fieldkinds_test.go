package abi

import (
	"reflect"
	"testing"
)

// FieldKind classifies every field of Context and InWords for the engine-heap
// root scanner and TestHeapContextFields (docs/engine-heap-design.md, "Maps of
// native frames").
type FieldKind uint8

const (
	FieldScalar FieldKind = iota // raw integer, count, flag, or bitmask (never traced)
	FieldAddr                    // non-heap address, code pointer, stack pointer, or Go table address
	FieldValue                   // tagged engine-heap Value or Slot (traced directly)
	FieldMapped                  // register/spill save area described by an active SafepointMap
	FieldGoPtr                   // Go-heap pointer owned by the VM (not an engine-heap Ref)
	FieldRef                     // raw engine-heap Ref / object handle (traced when live)
)

// ContextFieldKinds classifies every named field of Context. TestHeapContextFields
// verifies by reflection that every non-blank field of Context appears here and
// that no stale entries remain.
var ContextFieldKinds = map[string]FieldKind{
	"Locals":           FieldAddr,
	"Stack":            FieldAddr,
	"C2Turn":           FieldScalar,
	"ExitKind":         FieldScalar,
	"Ret":              FieldValue,
	"ReturnTo":         FieldAddr,
	"Consts":           FieldScalar,
	"CallState":        FieldAddr,
	"ExitPC":           FieldScalar,
	"ExitDepth":        FieldScalar,
	"ExitSite":         FieldScalar,
	"RetValue":         FieldValue,
	"BackEdges":        FieldGoPtr,
	"Live":             FieldScalar,
	"Base":             FieldScalar,
	"Level":            FieldScalar,
	"Code":             FieldScalar,
	"Bounds":           FieldGoPtr,
	"StackBase":        FieldAddr,
	"StackEnd":         FieldScalar,
	"StackTop":         FieldGoPtr,
	"StackHigh":        FieldGoPtr,
	"TailReturn":       FieldAddr,
	"Next":             FieldGoPtr,
	"Prev":             FieldGoPtr,
	"Global":           FieldRef,
	"LexNames":         FieldGoPtr,
	"GlobalLex":        FieldRef,
	"StringMethods":    FieldRef,
	"CharCodeAt":       FieldValue,
	"CharStrings":      FieldAddr,
	"StringProto":      FieldRef,
	"StringShape":      FieldAddr,
	"CharCodeAtOffset": FieldScalar,
	"This":             FieldValue,
	"ExitInlines":      FieldScalar,
	"ExitInlineFirst":  FieldScalar,
	"ViewOf":           FieldScalar,
	"ResumeBase":       FieldScalar,
	"NewTarget":        FieldRef,
	"Instance":         FieldValue,
	"Function":         FieldRef,
	"CallClosure":      FieldGoPtr,
	"ExitBack":         FieldAddr,
	"CallLink":         FieldGoPtr,
	"CallPool":         FieldGoPtr,
	"CallThis":         FieldAddr,
	"Hints":            FieldGoPtr,
	"Mega":             FieldGoPtr,
	"ProbeKey":         FieldScalar,
	"ProbeHash":        FieldScalar,
	"ProbeBack":        FieldAddr,
	"C2Base":           FieldScalar,
	"C2Due":            FieldScalar,
	"ExitDesc":         FieldAddr,
	"Regs":             FieldMapped,
	"XRegs":            FieldScalar,
	"GoOp":             FieldScalar,
	"GoKeep":           FieldScalar,
	"GoStatus":         FieldScalar,
	"GoResume":         FieldAddr,
	"GoSite":           FieldAddr,
	"GoState":          FieldAddr,
	"GoArgs":           FieldValue,
	"Host":             FieldGoPtr,
	"TailFrame":        FieldScalar,
	"FrameThis":        FieldAddr,
	"GoLast":           FieldAddr,
	"GenObject":        FieldRef,
	"GenCursor":        FieldRef,
	"GenEntry":         FieldAddr,
	"Native":           FieldGoPtr,
	"Argc":             FieldScalar,
	"Args":             FieldValue,
	"GenSent":          FieldValue,
	"GlobalEpoch":      FieldGoPtr,
	"HighSeen":         FieldScalar,
	"TypedEpoch":       FieldGoPtr,
	"SpillTemp":        FieldScalar,
	"CallLast":         FieldAddr,
	"CallTable":        FieldAddr,
	"JobHead":          FieldGoPtr,
	"JobCount":         FieldGoPtr,
	"Region":           FieldGoPtr,
	"NumberSlots":      FieldScalar,
	"NumberBack":       FieldAddr,
	"NumberTemps":      FieldScalar,
	"Records":          FieldScalar,
	"Record":           FieldMapped,
	"Given":            FieldScalar,
	"LongRecords":      FieldMapped,
	"LevelAt":          FieldAddr,
	"In":               FieldAddr,
	"CageBase":         FieldAddr,
	"ObjCageBase":      FieldAddr,
	"AllocCursor":      FieldAddr,
	"AllocLimit":       FieldAddr,
	"RememberObj":      FieldAddr,
	"ElemBarrier":      FieldAddr,
	"AllocSlow":        FieldAddr,
	"ShapeTable":       FieldAddr,
	"FrameMap":         FieldAddr,
	"LevelCellsKeep":   FieldGoPtr,
}

// InWordsFieldKinds classifies every named field of InWords.
var InWordsFieldKinds = map[string]FieldKind{
	"LevelArg":   FieldAddr,
	"InNC":       FieldGoPtr,
	"InPrevNL":   FieldScalar,
	"InPrevL":    FieldScalar,
	"InDepth0":   FieldScalar,
	"InDepth":    FieldScalar,
	"InLazy0":    FieldScalar,
	"InTop0":     FieldScalar,
	"InBaseTop":  FieldScalar,
	"InJitCtx":   FieldScalar,
	"InShared":   FieldScalar,
	"InRunAt":    FieldScalar,
	"InLive":     FieldScalar,
	"InCmpSt":    FieldAddr,
	"InCmpStage": FieldScalar,
	"InCmpWay":   FieldScalar,
	"InFramed":   FieldScalar,
	"InSnap":     FieldScalar,
	"InLinkRet":  FieldAddr,
	"InLinkFail": FieldAddr,
	"InLevel":    FieldAddr,
	"Kept":       FieldMapped,
	"RootArgc":   FieldScalar,
	"RootArgs":   FieldValue,
	"InSave":     FieldMapped,
	"InSaveF":    FieldScalar,
}

// TestHeapContextFields verifies the Context/InWords field-kind
// inventory invariant (docs/engine-heap-design.md, "Maps of native frames"):
// every non-blank field of Context and InWords has an explicit FieldKind entry,
// and no stale entries remain for removed fields.
func TestHeapContextFields(t *testing.T) {
	t.Parallel()
	check := func(name string, typ reflect.Type, kinds map[string]FieldKind) {
		seen := make(map[string]bool, typ.NumField())
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Name == "_" {
				continue
			}
			seen[f.Name] = true
			if _, ok := kinds[f.Name]; !ok {
				t.Errorf("%s.%s has no FieldKind entry in %sFieldKinds", name, f.Name, name)
			}
		}
		for k := range kinds {
			if !seen[k] {
				t.Errorf("%sFieldKinds has stale entry %q not present on %s", name, k, name)
			}
		}
	}
	check("Context", reflect.TypeFor[Context](), ContextFieldKinds)
	check("InWords", reflect.TypeFor[InWords](), InWordsFieldKinds)
}
