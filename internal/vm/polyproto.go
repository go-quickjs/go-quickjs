package vm

// Poly-proto support on Runtime.heap: the first ordinary object made on a
// fresh prototype stores its prototype in slot 0 (under atomProtoSlot) rather
// than creating a dedicated shape for that prototype.

func (r *Runtime) polyable(p Object) bool {
	if p == 0 || r.objFlags(p)&objProtoMet != 0 {
		return false
	}
	s := r.objShape(p)
	return s != nil && !s.unique && !s.loose && s.tree != nil && !s.tree.building
}

func polyRoot[_ any](t *shapeTree) *shape {
	if s := t.poly; s != nil {
		return s
	}
	base := &shape{tree: t, num: t.nextNum()}
	t.count++
	s := base.child(shapeEdge{key: atomProtoSlot, flags: propPrivate})
	if s == nil {
		return nil
	}
	t.poly = s
	return s
}

//go:noinline
func (r *Runtime) newPolyObject(p Object, n int) Object {
	root := polyRoot[struct{}](r.objShape(p).tree)
	if root == nil {
		return r.newRoomyObject(r.rootFor(ClassObject, p), ClassObject, n)
	}
	r.objAddFlags(p, objProtoMet)
	o := r.newShapedLiteral(root, ClassObject, n+1)
	r.objAppendVal(o, Obj(p))
	r.objAddFlags(o, objPolyProto)
	return o
}

//go:noinline
func (r *Runtime) newOrdinary(fd *funcData, root *shape, proto Object, n int) Object {
	if root == nil {
		if r.polyable(proto) {
			return r.newPolyObject(proto, n)
		}
	} else {
		if proto != 0 && (r.objFlags(proto)&objPolyProto != 0 || (r.objShape(proto) != nil && !r.objShape(proto).unique)) {
			r.optimizeAsPrototype(proto)
		}
		if c := fd.closure; c != nil && !c.sharedProtos {
			if r.objFlags(proto)&objProtoMet == 0 {
				c.freshProtos = true
				r.objAddFlags(proto, objProtoMet)
			} else if c.freshProtos {
				c.freshProtos, c.sharedProtos = false, true
				r.jitCodeKept(c)
			}
		}
	}
	return r.newRoomyObject(r.orRoot(root, ClassObject, proto), ClassObject, n)
}

//go:noinline
func (r *Runtime) polySetProto(o, p Object) bool {
	if r.objFlags(o)&objPolyProto == 0 {
		if r.objClass(o) != ClassObject || r.objValn(o) != 0 || (r.objShape(o) != nil && r.objShape(o).unique) || !r.polyable(p) {
			return false
		}
		var root *shape
		if s := r.objShape(o); s != nil && !s.unique && !s.loose && s.n == 0 && s.parent == nil &&
			s.rootClass != ctorRootClass && s.rootClass != emptyRootClass && s.tree == r.objShape(p).tree {
			if root = s.child(shapeEdge{key: atomProtoSlot, flags: propPrivate}); root != nil {
				root.proto = 0
			}
		}
		if root == nil {
			if root = polyRoot[struct{}](r.objShape(p).tree); root == nil {
				return false
			}
		}
		r.objAddFlags(p, objProtoMet)
		if r.objValc(o) == 0 && r.objFlags(o)&objInlineProps != 0 {
			r.leaveInlineProps(o, 1)
		}
		r.objSetShape(o, root)
		r.objAppendVal(o, Obj(p))
		r.noteApart(o, apartGrown)
		r.objAddFlags(o, objPolyProto)
		return true
	}
	r.objShape(o).protoChanged()
	v := Null
	if p != 0 {
		r.objAddFlags(p, objProtoMet)
		v = Obj(p)
	}
	r.storeProp(o, 0, v)
	return true
}

//go:noinline
func (r *Runtime) polyReread(c *propCache, o Object) {
	r.depoly(o)
	*c = propCache{shape: noShape, ownShape: noShape, fills: c.fills, poly: c.poly}
}

//go:noinline
func (r *Runtime) depoly(o Object) {
	var buf [8]Object
	chain := buf[:0]
	for p := r.objProto(o); p != 0 && r.objFlags(p)&objPolyProto != 0; p = r.objProto(p) {
		chain = append(chain, p)
	}
	for i := len(chain) - 1; i >= 0; i-- {
		r.depolyOne(chain[i])
	}
	r.depolyOne(o)
}

//go:noinline
func (r *Runtime) depolyOne(o Object) {
	p := r.objProto(o)
	s := r.objShape(o)
	s.protoChanged()
	var ns *shape
	if s.unique {
		ns = newUniqueShapeOn(s.tree, p, s.keys[:s.n], s.index)
	} else {
		ns = newUniqueShape(s.tree, p, append([]propKey(nil), s.keys[:s.n]...), s.index)
	}
	ns.borrowed = s.borrowed || !s.unique && s.index != nil
	if s.unique {
		passSide[struct{}](ns, s)
	}
	r.storeProp(o, 0, Undefined)
	r.objClearFlags(o, objPolyProto)
	r.objSetShape(o, ns)
	if verifyShapes {
		r.checkShape(o)
	}
}

const _ uint8 = uint8(objPolyProto>>8) - 1
