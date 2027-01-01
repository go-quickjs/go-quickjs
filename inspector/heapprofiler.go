package inspector

import (
	"math"
	"strconv"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// The HeapProfiler domain, as V8's agent has it (v8-heap-profiler-agent-impl.cc).

// heapProfiler is what a client has asked of the heap: each client has its own
// samples and its own recording, which end with it, and none ends another's, nor
// the host's (quickjs.WithHeapProfileRate).
type heapProfiler struct {
	sampler *vm.HeapSampler
	// timeline is the recording under way, stacks the stacks of what is
	// allocated during it, if they were asked for, and timer brings the next
	// look at the heap about.
	timeline *vm.HeapTimeline
	stacks   *vm.HeapSampler
	timer    *time.Timer
	// releaseIDs lets go of the objects' ids, which are good from the first
	// snapshot or recording until the client ends the domain or goes.
	releaseIDs func()
}

// timelineTick is the least time between two looks at the heap during a
// recording.
const timelineTick = 50 * time.Millisecond

func (c *session) dispatchHeapProfiler(method string, p params) (_ any, err error) {
	// An entry of its own: a client asks while no script runs too. What collects
	// does so here: where the goroutine's stack is not read, a collection is
	// refused under another function of the package's.
	g := c.t.vm.EnterEntry(true, nil)
	defer g.ExitTo(&err)
	switch method {
	case "HeapProfiler.collectGarbage":
		c.t.vm.GC()
	case "HeapProfiler.getSamplingProfile", "HeapProfiler.stopSampling":
		if c.heap.sampler != nil {
			c.t.vm.GC() // what is dead is in use no more
		}
	}
	result, err := c.heapRequest(method, p)
	g.Complete()
	return result, err
}

func (c *session) heapRequest(method string, p params) (any, error) {
	v, h := c.t.vm, &c.heap
	switch method {
	case "HeapProfiler.enable":
		return nil, nil
	case "HeapProfiler.disable":
		c.endHeapProfiler()
		return nil, nil
	case "HeapProfiler.collectGarbage":
		return nil, nil

	case "HeapProfiler.startSampling":
		rate, depth := 32768.0, 128.0
		if p.SamplingInterval != nil {
			rate = *p.SamplingInterval
		}
		if p.StackDepth != nil {
			depth = *p.StackDepth
		}
		if !(rate >= 1) {
			return nil, errorf("Invalid sampling interval")
		}
		if !(depth >= 1) {
			return nil, errorf("Invalid stack depth")
		}
		if h.sampler == nil {
			h.sampler = v.SampleHeap(vm.HeapSamplerConfig{Rate: uint64(min(rate, 1<<62)), Depth: int(min(depth, 1<<16)),
				KeepMinor: p.IncludeMinor, KeepMajor: p.IncludeMajor})
		}
		return nil, nil
	case "HeapProfiler.getSamplingProfile", "HeapProfiler.stopSampling":
		if h.sampler == nil {
			return nil, errorf("V8 sampling heap profiler was not started.")
		}
		profile := c.samplingProfile(h.sampler.Profile(true))
		if method == "HeapProfiler.stopSampling" {
			h.sampler.Stop()
			h.sampler = nil
		}
		return map[string]any{"profile": profile}, nil

	case "HeapProfiler.takeHeapSnapshot":
		c.holdHeapIDs()
		c.heapSnapshot(p.ReportProgress)
		return nil, nil
	case "HeapProfiler.startTrackingHeapObjects":
		if h.timeline == nil {
			c.holdHeapIDs()
			h.timeline = v.NewHeapTimeline()
			if p.TrackAllocations {
				h.stacks = v.SampleHeap(vm.HeapSamplerConfig{Depth: 64})
			}
			c.nextLook(timelineTick)
		}
		return nil, nil
	case "HeapProfiler.stopTrackingHeapObjects":
		if h.timeline != nil {
			c.lookAtHeap()
		}
		c.holdHeapIDs()
		c.heapSnapshot(p.ReportProgress)
		c.endRecording()
		return nil, nil

	case "HeapProfiler.getObjectByHeapObjectId":
		o, err := c.heapObject(p.ObjectID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": c.remote(vm.Obj(o), p.ObjectGroup)}, nil
	case "HeapProfiler.addInspectedHeapObject":
		// The console's $0, which it has not here: a client shows the object
		// it is told of nonetheless.
		_, err := c.heapObject(p.HeapObjectID)
		return nil, err
	case "HeapProfiler.getHeapObjectId":
		r := c.objects[p.ObjectID]
		if r == nil {
			return nil, errorf("Could not find object with given id")
		}
		id := uint64(0) // as V8 answers for what no snapshot has
		if r.value.IsObject() {
			id = v.HeapObjectID(r.value.Object())
		}
		return map[string]any{"heapSnapshotObjectId": strconv.FormatUint(id, 10)}, nil
	}
	return nil, &protocolError{-32601, "'" + method + "' wasn't found"}
}

// heapObject is the object that has id in a snapshot.
func (c *session) heapObject(id string) (vm.Object, error) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return 0, errorf("Invalid heap snapshot object id")
	}
	o, ok := c.t.vm.HeapObjectByID(n)
	if !ok {
		return 0, errorf("Object is not available")
	}
	return o, nil
}

func (c *session) heapUsage() map[string]any {
	v := c.t.vm
	g := v.EnterEntry(true, nil)
	defer g.Exit()
	u := v.HeapUsage()
	g.Complete()
	return map[string]any{"usedSize": u.Used, "totalSize": u.Total, "embedderHeapUsedSize": u.Records, "backingStorageSize": u.Payloads}
}

func (c *session) holdHeapIDs() {
	if c.heap.releaseIDs == nil {
		c.heap.releaseIDs = c.t.vm.HoldHeapIDs()
	}
}

// heapSnapshot sends a snapshot, with what a recording under way has found.
func (c *session) heapSnapshot(reportProgress bool) {
	cfg := vm.HeapSnapshotConfig{
		Chunk:    func(s string) { c.event("HeapProfiler.addHeapSnapshotChunk", map[string]any{"chunk": s}) },
		Timeline: c.heap.timeline,
		Stacks:   c.heap.stacks,
	}
	if reportProgress {
		cfg.Progress = func(done, total int) {
			e := map[string]any{"done": done, "total": total}
			if done == total {
				e["finished"] = true
			}
			c.event("HeapProfiler.reportHeapSnapshotProgress", e)
		}
	}
	c.t.vm.TakeHeapSnapshot(cfg)
}

// nextLook has the heap looked at after d.
func (c *session) nextLook(d time.Duration) {
	recording := c.heap.timeline
	c.heap.timer = time.AfterFunc(d, func() {
		c.t.vm.DebugPost(func() {
			if c.gone || c.heap.timeline != recording {
				return
			}
			g := c.t.vm.EnterEntry(true, nil)
			defer g.Exit()
			start := time.Now()
			c.lookAtHeap()
			g.Complete()
			// A look goes over all that lives: the script has three times as
			// long until the next.
			c.nextLook(max(timelineTick, 3*time.Since(start)))
		})
	})
}

// lookAtHeap tells the client what has changed since the last look, and what the
// last object's id is.
func (c *session) lookAtHeap() {
	changed, last := c.heap.timeline.Tick()
	if len(changed) != 0 {
		update := make([]uint64, 0, 3*len(changed))
		for _, s := range changed {
			update = append(update, uint64(s.Index), s.Count, s.Bytes)
		}
		c.event("HeapProfiler.heapStatsUpdate", map[string]any{"statsUpdate": update})
	}
	c.event("HeapProfiler.lastSeenObjectId", map[string]any{
		"lastSeenObjectId": last, "timestamp": float64(time.Now().UnixMicro()) / 1000,
	})
}

func (c *session) endRecording() {
	h := &c.heap
	if h.timer != nil {
		h.timer.Stop()
	}
	if h.stacks != nil {
		h.stacks.Stop()
	}
	h.timeline, h.stacks, h.timer = nil, nil, nil
}

// leaveHeap is endHeapProfiler for a client that is gone, in an entry of its own.
func (c *session) leaveHeap() {
	g := c.t.vm.EnterEntry(true, nil)
	defer g.Exit()
	c.endHeapProfiler()
	g.Complete()
}

// endHeapProfiler ends all that the client has asked of the heap.
func (c *session) endHeapProfiler() {
	h := &c.heap
	c.endRecording()
	if h.sampler != nil {
		h.sampler.Stop()
		h.sampler = nil
	}
	if h.releaseIDs != nil {
		h.releaseIDs()
		h.releaseIDs = nil
	}
}

// samplingProfile is p as a client is told it: a function is where it begins,
// and has the bytes in use that it allocated.
func (c *session) samplingProfile(p *vm.HeapProfile) map[string]any {
	tree := p.Tree()
	self := make([]float64, len(tree.Nodes))
	for i := range p.Stacks {
		self[tree.Of[i]] += p.Stacks[i].InuseBytes
	}
	samples := []any{}
	for _, s := range p.Samples {
		samples = append(samples, map[string]any{"size": math.Round(s.Bytes), "nodeId": tree.Of[s.Stack] + 1, "ordinal": s.Ordinal})
	}
	var node func(at int) map[string]any
	node = func(at int) map[string]any {
		n := &tree.Nodes[at]
		frame := map[string]any{"functionName": "(root)", "scriptId": "0", "url": "", "lineNumber": -1, "columnNumber": -1}
		if n.Frame >= 0 {
			f := &p.Frames[n.Frame]
			frame["functionName"] = f.Name
			if f.TopLevel {
				frame["functionName"] = ""
			}
			if f.Debug != nil {
				frame["scriptId"], frame["url"] = strconv.Itoa(f.Debug.ID), c.t.urlOf(f.Debug)
			}
			if f.StartLine > 0 {
				frame["lineNumber"], frame["columnNumber"] = f.StartLine-1, f.StartColumn-1
			}
		}
		children := []any{}
		for _, k := range n.Children {
			children = append(children, node(k))
		}
		return map[string]any{"callFrame": frame, "selfSize": math.Round(self[at]), "id": at + 1, "children": children}
	}
	return map[string]any{"head": node(0), "samples": samples}
}
