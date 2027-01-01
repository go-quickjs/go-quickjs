package heap

import (
	"runtime"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// askingHosts is n hosts whose values count together in v.
func askingHosts(t *testing.T, n int, v *gopace.Values) []*asking {
	t.Helper()
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	keepGoOff(t)
	hosts := make([]*asking, n)
	for i := range hosts {
		hosts[i] = newAskingOf(t, v)
	}
	return hosts
}

// askedOf is how many cycles the hosts have asked for.
func askedOf(hosts []*asking) (n uint64) {
	for _, a := range hosts {
		n += a.asked()
	}
	return n
}

// TestManyHostsAskTogether: what the hosts of many heaps are given between two cycles of Go's
// is what one host is, though none of them comes to it by itself, and what they drop is no
// reason to wait longer. So their tables stay as large as what is kept and what three
// distances bring: what was dropped before the last mark began goes by it, or by the next
// where it was in a group with a value that is kept, and the third is given meanwhile.
func TestManyHostsAskTogether(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts cycles asked for.
	const (
		many  = 40
		keeps = 1000
		reads = 75_000 // of each host
		turn  = 250
	)
	hosts := askingHosts(t, many, new(gopace.Values))
	kept := make([][]*RootCell, many)
	for i := range kept {
		kept[i] = make([]*RootCell, keeps)
	}
	for _, a := range hosts {
		a.cycle()
	}
	most := int(many*keeps + 3*(askLeast+many*askEvery+slack)/cellBytes)
	was, values, slots, made := askedOf(hosts), 0, 0, 0
	for read := 0; read < reads; read += turn {
		for i, a := range hosts {
			for n := read; n < read+turn; n++ {
				if cell := a.read(); n%32 == 0 {
					kept[i][n/32%keeps] = cell
				}
			}
		}
		live, room := 0, 0
		for _, a := range hosts {
			live += a.h.hostRoots.liveCount
			room += a.h.hostRoots.slots
		}
		values, slots = max(values, live), max(slots, room)
		if n := askedOf(hosts); n != was {
			was = n
			made++
			for _, a := range hosts {
				a.h.CycleSeen()
			}
			runtime.GC()
			for _, a := range hosts {
				a.h.CycleSeen()
				for more := true; more; {
					_, more = a.h.LookDropped()
				}
			}
		}
	}
	if values > most {
		t.Errorf("%d hosts held %d values at the most, want %d", many, values, most)
	}
	if room := most + many*rootSlots; slots > room {
		t.Errorf("%d hosts had %d slots at the most, want %d", many, slots, room)
	}
	// A value counts for its cell, and for a weak pointer of its own at the most.
	least, due := int(many*reads*cellBytes/askLeast/2), int(many*reads*(cellBytes+weakBytes)/askLeast)
	if made < least || made > due {
		t.Errorf("%d cycles were asked for, want %d to %d", made, least, due)
	}
	t.Logf("%d values and %d slots at the most, %d cycles asked for", values, slots, made)
	runtime.KeepAlive(kept)
}

// TestHostsThatComeAtOnceAskOnce: several hosts pass the distance while the cycle asked for is
// under way: no other is asked for until as much has been given again.
func TestHostsThatComeAtOnceAskOnce(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts cycles asked for.
	const many = 8
	v := new(gopace.Values)
	hosts := askingHosts(t, many, v)
	for _, a := range hosts {
		a.cycle()
	}
	was := askedOf(hosts)
	var all sync.WaitGroup
	for _, a := range hosts { // each on a goroutine of its own, as a runtime of a host's
		all.Go(func() {
			for range (askLeast + askLeast/4) / cellBytes / many {
				a.read()
			}
		})
	}
	all.Wait()
	if n := askedOf(hosts) - was; n != 1 {
		t.Errorf("%d hosts that came to the distance at once asked for %d cycles, want 1", many, n)
	}
}

// TestValuesOfClosedHeapsAreTakenOff: what a heap's values take is taken off the sum as it is
// closed, or is found dropped by Go's collector, so that the sum is as before once all are
// gone. That is so of the process's own sum, which a heap has its values count in.
func TestValuesOfClosedHeapsAreTakenOff(t *testing.T) {
	// Serial: forces collections (runtime.GC), and reads the process's sum.
	if goMemory {
		t.Skip("the heap lies on Go's, which no cleanup gives back")
	}
	const values = 20_000
	given := func(cfg Config, close bool, keep int) {
		h, err := New(cfg)
		if err != nil {
			t.Error(err)
			return
		}
		kept := cellList(keep)
		for n := range values {
			if !h.Joins() {
				h.AskOften()
			}
			if c := h.NewHostRoot(Undefined); n < keep {
				kept = append(kept, c)
			}
		}
		if close {
			h.Close()
			h.Close()
			for _, c := range kept {
				h.ReleaseHostRoot(c)
			}
		}
		runtime.KeepAlive(kept)
	}
	for _, own := range []*gopace.Values{new(gopace.Values), nil} {
		sum, name := own, "a sum of their own"
		if own == nil {
			sum, name = &gopace.AllValues, "the process's"
		}
		cfg := Config{GoGC: func() {}, Values: own}
		before := sum.Held()
		asking, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		kept := asking.NewHostRoot(Undefined)
		asking.tellValues()
		if now := sum.Held(); now.Unknown <= before.Unknown || now.Objects != before.Objects+objectLeast {
			t.Errorf("%s: with one value more it is %+v, and was %+v", name, now, before)
		}
		runtime.KeepAlive(kept)
		asking.Close()

		var all sync.WaitGroup
		for i := range 8 { // each on a goroutine of its own, as a runtime of a host's
			all.Go(func() { given(cfg, i%2 == 0, i*values/8) })
		}
		all.Wait()
		for range 50 { // a word left in a register may hold one
			if sum.Held() == before {
				break
			}
			runtime.GC()
			gopace.EndDropped()
			runtime.Gosched()
		}
		if now := sum.Held(); now != before {
			t.Errorf("%s: once all heaps are gone it is %+v, and was %+v", name, now, before)
		}
	}
}

// TestValueGivenLateCountsForItself: what a script has allocated since its host was last
// given a value counts for no more than what one may hold that has a group to itself; and the
// last that it was given count as it is closed, without what that has given back.
func TestValueGivenLateCountsForItself(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	a := newAsking(t)
	a.cycle()
	since := func() uint64 {
		n, _ := a.h.values().Since(0, 0, 0)
		return n
	}
	for range 64 {
		if _, err := a.h.AllocFlatASCIIString(string(make([]byte, groupBytes))); err != nil {
			t.Fatal(err)
		}
	}
	a.h.tellValues()
	if n := since(); n > askEvery {
		t.Errorf("%d bytes count for values, and none was given", n)
	}
	a.h.NewHostRoot(a.v)
	a.h.tellValues()
	if n := since(); n < groupBytes || n > groupBytes+askEvery {
		t.Errorf("%d bytes count for one value, want %d or little more", n, groupBytes)
	}
	was := since()
	if _, err := a.h.AllocFlatASCIIString(string(make([]byte, groupBytes))); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		a.h.NewHostRoot(a.v)
	}
	a.h.Close()
	if n := since() - was; n < 10*cellBytes || n > 10*(cellBytes+weakBytes) {
		t.Errorf("%d bytes count for the 10 values a heap was given before it was closed, want %d or little more", n, 10*cellBytes)
	}
}

// TestBrokenGroupsCountForNoValue: a group that is broken up is no value that the host was
// given, and what has been allocated by then counts for none.
func TestBrokenGroupsCountForNoValue(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	keepGoOff(t)
	a := newAskingOf(t, new(gopace.Values))
	kept := a.give(4 * groupMost)
	since := func() uint64 {
		a.h.tellValues()
		n, _ := a.h.values().Since(0, 0, 0)
		return n
	}
	was := since()
	for range 8 {
		if _, err := a.h.AllocFlatASCIIString(string(make([]byte, groupBytes))); err != nil {
			t.Fatal(err)
		}
	}
	if !a.h.BreakGroups() {
		t.Fatal("there is no group")
	}
	if n := since(); n != was {
		t.Errorf("%d bytes count for values, %d before the groups were broken up, and none was given", n, was)
	}
	a.h.NewHostRoot(a.v)
	if n := since() - was; n < groupBytes || n > groupBytes+cellBytes+weakBytes {
		t.Errorf("%d bytes count for the one given then, want %d or little more", n, groupBytes)
	}
	runtime.KeepAlive(kept)
}
