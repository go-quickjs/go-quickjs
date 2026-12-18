//go:build quickjs_shapecheck

package vm

// shapeCheck turns on the shape tree's checks: a sweep that drops a kept
// layout, a dropped one kept, an object moved to a layout of other keys
// panic (sweepShapes, rememberSlow, undropSlow).
const shapeCheck = true
