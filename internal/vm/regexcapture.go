package vm

import "encoding/binary"

// captureDelta decodes the first of a replacement's capture positions in
// block (captureReplacement's blocks), as binary.Varint decodes a varint,
// and the bytes it took.
//
// It is binary.Varint's work, not a call of it: Varint is a function of
// its own, which, linked for this, came before wtf8.Scan and moved it,
// where json_parse_unicode spends a quarter of its instructions; Uvarint
// is inlined. The file's name sorts it after reg_yieldstar.go and before
// regexp_a_layoutpad.go (regexp_capture.go would sort after the pad), so
// that the R pad takes up its size and the code after the pad keeps its
// place.
func captureDelta(block []byte) (int64, int) {
	u, n := binary.Uvarint(block)
	return int64(u>>1) ^ -int64(u&1), n
}
