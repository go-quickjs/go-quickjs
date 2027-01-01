package vm

import "testing"

func TestUncachedGetter(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const proto = {get valueOf() { return this.x; }};
		const obj = Object.create(proto);
		obj.x = 42;
		for (let i = 0; i < 100; i++) Reflect.get(proto, "valueOf", obj);
		obj
	`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.getProp(v.Object(), atomValueOf, v)
	if err != nil || !got.IsNumber() || got.Number() != 42 {
		t.Fatalf("inherited getter returned %v, %v", got, err)
	}
	limit := r.maxFrames
	r.maxFrames = r.frameDepth
	_, err = r.getProp(v.Object(), atomValueOf, v)
	r.maxFrames = limit
	if _, ok := err.(*Thrown); !ok || err.Error() != "RangeError: maximum call stack size exceeded" {
		t.Fatalf("getter at the frame limit: %v", err)
	}
	got, err = r.Run(compileForTest(t, `
		let reads = 0;
		Object.defineProperty(obj, "x", {get() { reads++; throw 17; }});
		let caught;
		try { Reflect.get(proto, "valueOf", obj); } catch (e) { caught = e; }
		[caught, reads].join("|")
	`))
	if err != nil || !got.IsString() || r.strGo(got.String()) != "17|1" {
		t.Fatalf("throwing getter returned %v, %v", got, err)
	}
}

func TestUncachedSetter(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const proto = {set valueOf(x) { this.x = x; }};
		const obj = Object.create(proto);
		for (let i = 0; i < 100; i++) Reflect.set(proto, "valueOf", i, obj);
		obj
	`))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := r.setProp(v.Object(), atomValueOf, Int(42), v, true); !ok || err != nil {
		t.Fatalf("inherited setter returned %v, %v", ok, err)
	}
	limit := r.maxFrames
	r.maxFrames = r.frameDepth
	_, err = r.setProp(v.Object(), atomValueOf, Int(43), v, true)
	r.maxFrames = limit
	if _, ok := err.(*Thrown); !ok || err.Error() != "RangeError: maximum call stack size exceeded" {
		t.Fatalf("setter at the frame limit: %v", err)
	}
	got, err := r.Run(compileForTest(t, "obj.x"))
	if err != nil || !got.IsNumber() || got.Number() != 42 {
		t.Fatalf("setter left %v, %v", got, err)
	}
}
