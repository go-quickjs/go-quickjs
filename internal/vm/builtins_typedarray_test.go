package vm

import "testing"

// TestElemTablesAgree pins what the element fast paths derive from elemInfos
// to elemInfos itself: elemShifts gives each type's size as a power of two,
// and setElem tells a BigInt type by its kind's place after elemBigInt64.
// An element type added to one table and not the others fails here.
func TestElemTablesAgree(t *testing.T) {
	t.Parallel()
	for k, info := range elemInfos {
		if info.name == "" {
			continue
		}
		if got := 1 << (elemShifts[k&15] & 7); got != info.size {
			t.Errorf("%s: elemShifts gives %d bytes, elemInfos %d", info.name, got, info.size)
		}
		if big := elemType(k) >= elemBigInt64; big != info.big {
			t.Errorf("%s: kind >= elemBigInt64 is %v, elemInfos.big %v", info.name, big, info.big)
		}
	}
	if len(elemInfos) > len(elemShifts) {
		t.Errorf("%d element types, elemShifts has room for %d", len(elemInfos), len(elemShifts))
	}
}

func TestTypedArrayNumericSourceSnapshot(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const a = [{ valueOf() { a[1] = 99; return 1; } }, 2];
		const log = [new Int16Array(a).join(), new Uint8ClampedArray([2.5, 3.5]).join(),
			new BigInt64Array([-1n, 2n ** 64n]).join(),
			Object.is(new Float64Array([-0])[0], -0)];
		const proto = Object.getPrototypeOf([].values());
		const next = proto.next;
		let reads = 0;
		Object.defineProperty(proto, "next", {get() { reads++; return next; }});
		log.push(new Float32Array([3, 4]).join(), reads);
		log.join("|")
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String().Go(); got != "1,2|2,4|-1,0|true|3,4|1" {
		t.Fatalf("typed array source: %s", got)
	}
}
