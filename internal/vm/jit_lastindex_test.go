//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITRegExpLeavesKeepLastIndex reads a RegExp's lastIndex -- a number, a
// string, an object, a BigInt, undefined -- gives the RegExp to each of the
// built-ins native code calls without a frame, and uses what it read: what
// the call answers or throws, and what lastIndex holds after it, are the
// interpreter's, of a RegExp, one whose lastIndex cannot be written and a
// subclass's. A global RegExp's match, replace and replaceAll write 0 over
// lastIndex, which had cleared the pointer native code read again of a
// value it had read there before.
func TestJITRegExpLeavesKeepLastIndex(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		class Sub extends RegExp {}
		const show = v => typeof v + ' ' + (v !== null && typeof v === 'object' ? v.v : String(v));
		const fs = {
			replace(re, s) { const t = re.lastIndex; let k; try { k = s.replace(re, 'x') } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
			dead(re, s) { const t = re.lastIndex; let k; try { s.replace(re, 'x') } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
			template(re, s) { const t = re.lastIndex; let k; try { k = s.replace(re, '[$&]') } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
			replaceAll(re, s) { const t = re.lastIndex; let k; try { k = s.replaceAll(re, 'x') } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
			match(re, s) { const t = re.lastIndex; let k; try { k = s.match(re) } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
			search(re, s) { const t = re.lastIndex; let k; try { k = s.search(re) } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
			split(re, s) { const t = re.lastIndex; let k; try { k = s.split(re) } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
			exec(re, s) { const t = re.lastIndex; let k; try { k = re.exec(s) } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
			test(re, s) { const t = re.lastIndex; let k; try { k = re.test(s) } catch (e) { k = e } return show(t) + k + show(re.lastIndex) },
		};
		const values = {
			number: i => i % 9,
			string: i => String(1000 + i).slice(1),
			object: i => ({ v: 'object ' + i, valueOf() { return i % 5 } }),
			undefined: i => undefined,
			bigint: i => 12345678901234567890n + BigInt(i),
		};
		function each(f, value, make) {
			let out = '';
			for (const flags of f === fs.replaceAll ? ['g', 'gy', 'gu'] : ['g', 'y', 'gy', '', 'gu']) for (let i = 0; i < 40; i++) {
				const re = make === 'sub' ? new Sub('b+', flags) : new RegExp('b+', flags);
				re.lastIndex = values[value](i);
				if (make === 'readonly') Object.defineProperty(re, 'lastIndex', { writable: false });
				out += f(re, i % 7 ? 'abbcabd' : 'ccc') + ';';
			}
			return out;
		}
	`
	for _, f := range []string{"replace", "dead", "template", "replaceAll", "match", "search", "split", "exec", "test"} {
		for _, value := range []string{"number", "string", "object", "undefined", "bigint"} {
			t.Run(f+"/"+value, func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
				_, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
				// Warmed by RegExps the leaf's call takes, then given what
				// it may not.
				run("each(fs." + f + ", 'number', '')")
				for _, make := range []string{"", "readonly", "sub", ""} {
					run("each(fs." + f + ", '" + value + "', '" + make + "')")
				}
			})
		}
	}
}
