package vm

import (
	"encoding/binary"
	"math"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

//go:noinline
func (r *Runtime) elemAt(obj, key Value) (Value, bool) {
	if !obj.IsObject() {
		return Undefined, false
	}
	o := obj.object()
	kn := key.Number()
	i, e := uint32(kn), r.objElems(o)
	if float64(i) != kn || uint(i) >= uint(len(e)) || r.objFlags(o)&objMappedArguments != 0 {
		if r.objClass(o) != ClassTypedArray || float64(i) != kn {
			return Undefined, false
		}
		t, ok := r.objData(o).(*typedArrayData)
		if !ok || uint(i) >= uint(t.fixedLength) {
			return Undefined, false
		}
		st := t.st
		if st == nil || t.end > len(st.bytes) {
			return Undefined, false
		}
		b, j := st.bytes[t.byteOffset:t.end], int(i)
		switch t.kind {
		case elemInt8:
			return Int(int(int8(b[j]))), true
		case elemUint8, elemUint8Clamped:
			return Int(int(b[j])), true
		case elemInt16:
			return Int(int(int16(binary.LittleEndian.Uint16(b[j<<1:])))), true
		case elemUint16:
			return Int(int(binary.LittleEndian.Uint16(b[j<<1:]))), true
		case elemInt32:
			return Int32(int32(binary.LittleEndian.Uint32(b[j<<2:]))), true
		case elemUint32:
			return Uint32(binary.LittleEndian.Uint32(b[j<<2:])), true
		case elemFloat32:
			return Float(float64(math.Float32frombits(binary.LittleEndian.Uint32(b[j<<2:])))), true
		case elemFloat64:
			return Float(math.Float64frombits(binary.LittleEndian.Uint64(b[j<<3:]))), true
		}
		return Undefined, false
	}
	p := &e[i]
	if holeAt(p) {
		return Undefined, false
	}
	return *p, true
}

//go:noinline
func (r *Runtime) setElemFast(o, k, v Value) bool {
	if !o.IsObject() {
		return false
	}
	a := o.object()
	kn := k.Number()
	i, e := uint32(kn), r.objElems(a)
	if float64(i) != kn || uint(i) >= uint(len(e)) || r.objFlags(a)&(objMappedArguments|objSharedElems) != 0 {
		if r.objClass(a) != ClassTypedArray || float64(i) != kn || !v.IsNumber() {
			return false
		}
		t, ok := r.objData(a).(*typedArrayData)
		if !ok || uint(i) >= uint(t.fixedLength) {
			return false
		}
		st := t.st
		if st == nil || t.end > len(st.bytes) || st.immutable {
			return false
		}
		b, n, j := st.bytes[t.byteOffset:t.end], v.Number(), int(i)
		x := int32(n)
		switch t.kind {
		case elemInt8, elemUint8:
			if float64(x) != n {
				return false
			}
			b[j] = byte(x)
		case elemInt16, elemUint16:
			if float64(x) != n {
				return false
			}
			binary.LittleEndian.PutUint16(b[j<<1:], uint16(x))
		case elemInt32, elemUint32:
			if float64(x) != n {
				return false
			}
			binary.LittleEndian.PutUint32(b[j<<2:], uint32(x))
		case elemFloat32:
			binary.LittleEndian.PutUint32(b[j<<2:], math.Float32bits(float32(n)))
		case elemFloat64:
			binary.LittleEndian.PutUint64(b[j<<3:], math.Float64bits(n))
		default:
			return false
		}
		return true
	}
	if holeAt(&e[i]) {
		return false
	}
	r.storeElem(a, i, v)
	return true
}

func holeAt(p *Value) bool { return *p == elemHole }

func isBitwise(op bytecode.Op) bool {
	switch op {
	case bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor, bytecode.OpShl, bytecode.OpShr, bytecode.OpUShr:
		return true
	}
	return false
}

func toInt32(f float64) int32 {
	if i := int32(f); float64(i) == f {
		return i
	}
	return jsnum.ToInt32(f)
}

func (r *Runtime) callRest(o Object, fd *funcData, this Value, args []Value) (Value, error) {
	if fd != nil && fd.native == nil && !fd.bound &&
		fd.closure != nil && fd.closure.realm == r.Realm {
		if fn := fd.closure.fn; fn.DirectCall {
			if err := r.tick(); err != nil {
				return Undefined, err
			}
			if c := fd.closure.reg; c == nil {
			} else if leaf := c.rc.Leaf; leaf == bytecode.LeafPure {
				if pureFirst(fd, c.rc) {
					if v, ok := r.pureCall(o, fd, this, args); ok {
						return v, nil
					}
				}
			} else if leaf != bytecode.LeafNone && this.IsObject() {
				if v, ok := r.leafCall(fd.closure, this.Object(), args); ok {
					return v, nil
				}
			}
			newTarget := Undefined
			if fd.arrow {
				this, newTarget = r.arrowThis(o), fd.extra.newTarget()
			}
			v, err := r.runFD(fd.closure, this, args, newTarget, o, fd)
			if err == errNoSuper {
				err = r.throwError(errReference, "%s", errNoSuper.Error())
			}
			if !fd.planned {
				planCall(fd)
			}
			return v, err
		}
	}
	if fd != nil && fd.mathOp != 0 {
		if v, ok := r.mathCall(fd.mathOp, args); ok {
			return v, nil
		}
	}
	if o == r.callFn {
		return r.callThrough(o, this, args)
	}
	if fd != nil && fd.native != nil && !fd.bound && (fd.realm == nil || fd.realm == r.Realm) {
		if op := fd.elemOp; op >= elemNativeFirst {
			if r.meter == nil && leafChecks[op](r, this, args) {
				v, err := r.callNative(fd, this, args)
				if err == nil {
					return v, nil
				}
			}
		} else if op != 0 {
			if v, ok := r.pureElemOp(op, this, args, true); ok {
				return v, nil
			}
		}
		if err := r.tick(); err != nil {
			return Undefined, err
		}
		if err := r.nativeFrame(o, fd, this, args, Undefined); err != nil {
			return Undefined, err
		}
		v, err := r.callNative(fd, this, args)
		r.frameDepth--
		if r.meter != nil && err == nil {
			err = r.chargeResult(v)
		}
		return v, err
	}
	return r.call(Obj(o), this, args)
}
