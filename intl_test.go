package quickjs_test

import (
	"bufio"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// Intl is held against a full ICU rather than against what it was written to
// do: testdata/intl_golden.txt is what node's ICU answered for a corpus of
// formatting calls, and this runs the same calls here.
//
// A handful of cases differ, and they are listed below rather than hidden:
// either the data carried here cannot express them or conformance deliberately
// corrects an upstream engine divergence. The count is checked too, so that a
// change which fixes one of them or breaks something else is noticed.
func TestIntlMatchesICU(t *testing.T) {
	t.Parallel()
	file, err := os.Open("testdata/intl_golden.txt")
	if err != nil {
		t.Skip("no golden file: run node testdata/intl_golden.js > testdata/intl_golden.txt")
	}
	defer file.Close()

	rt := quickjs.New()
	defer rt.Close()

	// Node 26 and Chrome use h12 here despite ECMA-402's Japanese h11
	// preference. Standards mode corrects it; WithNodeQuirks preserves it.
	known := []string{
		`new Intl.DateTimeFormat("ja", {"timeZone":"UTC","hour":"numeric",` +
			`"minute":"2-digit","hour12":true})`,
	}

	var differences []string
	cases, checked := 0, 0
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scan.Scan() {
		line := scan.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		source, quoted, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		want, err := strconv.Unquote(quoted)
		if err != nil {
			t.Fatalf("%s: %v", source, err)
		}
		cases++

		v, err := rt.Eval(source)
		if err != nil {
			differences = append(differences, source+"\n   failed: "+err.Error())
			continue
		}
		if got := v.String(); got != want {
			differences = append(differences,
				source+"\n   got  "+strconv.Quote(got)+"\n   want "+strconv.Quote(want))
			continue
		}
		checked++
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if cases == 0 {
		t.Fatal("the golden file is empty")
	}

	var unexpected []string
	seenKnown := make([]bool, len(known))
	for _, d := range differences {
		explained := false
		for i, mark := range known {
			if strings.Contains(d, mark) {
				explained = true
				seenKnown[i] = true
				break
			}
		}
		if !explained {
			unexpected = append(unexpected, d)
		}
	}
	sort.Strings(unexpected)
	if len(unexpected) > 0 {
		t.Errorf("%d of %d cases differ from ICU for reasons that are not known:\n%s",
			len(unexpected), cases, strings.Join(unexpected[:min(len(unexpected), 20)], "\n"))
	}
	for i, seen := range seenKnown {
		if !seen {
			t.Errorf("known ICU difference no longer occurs; remove its allowance: %s", known[i])
		}
	}
	// Every allowance above names one exact golden case.
	if len(differences) > len(known) {
		t.Errorf("%d cases differ from ICU, which is more than the %d named differences",
			len(differences), len(known))
	}
	t.Logf("%d of %d cases match ICU exactly (%.2f%%)", checked, cases,
		100*float64(checked)/float64(cases))
}

// What Intl does is data, and this is the reading of it: a handful of cases
// whose answers are worth seeing written down.
func TestIntlFormats(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		// The separators, the grouping, and the digits are the language's.
		{`new Intl.NumberFormat("en").format(1234567.891)`, "1,234,567.891"},
		{`new Intl.NumberFormat("de").format(1234567.891)`, "1.234.567,891"},
		{`new Intl.NumberFormat("en-IN").format(12345678)`, "1,23,45,678"},
		{`new Intl.NumberFormat("es").format(1234)`, "1234"},
		{`new Intl.NumberFormat("ar-EG").format(1234.5)`, "١٬٢٣٤٫٥"},

		// Money, which has a symbol, a place for it, and its own number of
		// decimal places.
		{`new Intl.NumberFormat("en", {style: "currency", currency: "USD"}).format(9.5)`, "$9.50"},
		{`new Intl.NumberFormat("de", {style: "currency", currency: "EUR"}).format(9.5)`, "9,50\u00a0€"},
		{`new Intl.NumberFormat("ja", {style: "currency", currency: "JPY"}).format(1200)`, "￥1,200"},
		{`new Intl.NumberFormat("en", {style: "currency", currency: "USD"}).format(-1)`, "-$1.00"},
		{`new Intl.NumberFormat("ko-KR", {style: "unit", unit: "kilometer-per-hour",
		    unitDisplay: "long"}).formatToParts(-987)
		    .map(p => p.type + "=" + p.value).join("|")`,
			"unit=시속|literal= |minusSign=-|integer=987|unit=킬로미터"},
		{`new Intl.NumberFormat("en-US", {style: "currency", currency: "USD",
		    signDisplay: "always"}).formatRange(2.9, 3.1)`, "+$2.90–3.10"},
		{`new Intl.NumberFormat("pt-PT", {style: "currency", currency: "EUR",
		    maximumFractionDigits: 0}).formatRange(3, 5)`, "3 - 5\u00a0€"},

		// Shortening a number is part of the language too: thousands in
		// English, ten-thousands in Japanese, lakh in India.
		{`new Intl.NumberFormat("en", {notation: "compact"}).format(1234567)`, "1.2M"},
		{`new Intl.NumberFormat("ja", {notation: "compact"}).format(12345678)`, "1235万"},
		{`new Intl.NumberFormat("en-IN", {notation: "compact"}).format(12345678)`, "1.2Cr"},
		{`new Intl.NumberFormat("de", {notation: "compact", compactDisplay: "long"}).format(2e6)`,
			"2 Millionen"},

		// Dates: the order of the fields, the names of the months, and the
		// word that joins a date to a time.
		{`new Intl.DateTimeFormat("en", {dateStyle: "full", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "Friday, January 5, 2024"},
		{`new Intl.DateTimeFormat("de", {dateStyle: "full", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "Freitag, 5. Januar 2024"},
		{`new Intl.DateTimeFormat("ja", {dateStyle: "long", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "2024年1月5日"},
		{`new Intl.DateTimeFormat("en", {dateStyle: "long", timeStyle: "short", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5, 15, 4))`, "January 5, 2024 at 3:04 PM"},
		// Polish declines its months: the fifth of January is not January.
		{`new Intl.DateTimeFormat("pl", {month: "long", day: "numeric", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "5 stycznia"},
		{`new Intl.DateTimeFormat("pl", {month: "long", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "styczeń"},
		{`new Intl.DateTimeFormat("en-US", {year: "numeric", month: "short", day: "numeric",
		    timeZone: "UTC"}).formatRange(Date.UTC(2019, 0, 3), Date.UTC(2019, 0, 5))`,
			"Jan 3\u2009–\u20095, 2019"},
		// Thailand counts its years from another era.
		{`new Intl.DateTimeFormat("th", {dateStyle: "long", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "5 มกราคม 2567"},
		{`new Intl.DateTimeFormat("sc", {calendar: "hebrew", dateStyle: "full",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`,
			"chenàbura 24 de tevet de su 5784 a.m."},
		{`new Intl.DateTimeFormat("ksh", {calendar: "buddhist", dateStyle: "full",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`,
			"Friidaach, 5. Jannewa 2567 BE"},
		// ICU 78 selects its week-year field for a few locale/calendar
		// combinations whose formatToParts implementation aborts in Node.
		{`new Intl.DateTimeFormat("gl", {calendar: "buddhist", dateStyle: "full",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`,
			"venres, 5 de xaneiro de 2024 BE"},
		{`new Intl.DateTimeFormat("my", {calendar: "coptic", year: "numeric",
		    month: "numeric", day: "numeric", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "AM ၂၆/၀၄/၁၇၄၀"},
		{`new Intl.DateTimeFormat("ksh", {calendar: "buddhist", year: "numeric",
		    month: "numeric", timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`,
			"2024-01"},
		{`new Intl.DateTimeFormat("gl", {calendar: "buddhist", dateStyle: "full",
		    timeZone: "UTC"}).format(Date.UTC(2016, 0, 1))`,
			"venres, 1 de xaneiro de 2015 BE"},
		{`new Intl.DateTimeFormat("my", {calendar: "buddhist", year: "numeric",
		    month: "numeric", day: "numeric", timeZone: "UTC"})
		    .format(Date.UTC(2015, 11, 27))`, "BE ၂၇/၁၂/၂၀၁၆"},
		{`["sc", "ksh"].map(locale => new Intl.DateTimeFormat(locale)
		    .resolvedOptions().locale).join(",")`, "sc,ksh"},

		// And a calendar may be asked for outright: the Islamic year is
		// eleven days shorter than this one, the Hebrew year has a
		// thirteenth month in seven years out of nineteen, and the Japanese
		// year is counted from the start of a reign and named after it.
		{`new Intl.DateTimeFormat("en-u-ca-islamic-civil", {dateStyle: "long",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "Jumada II 23, 1445 AH"},
		{`new Intl.DateTimeFormat("en-u-ca-hebrew", {dateStyle: "long",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "24 Tevet 5784"},
		{`new Intl.DateTimeFormat("en-u-ca-hebrew", {dateStyle: "short",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "24 Tevet 5784"},
		{`new Intl.DateTimeFormat("be-u-ca-buddhist", {month: "long", day: "numeric",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "5 студзеня"},
		{`new Intl.DateTimeFormat("bg-u-ca-buddhist", {dateStyle: "full",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "петък, 5 януари 2567 г. BE"},
		{`new Intl.DateTimeFormat("ccp-u-ca-buddhist", {dateStyle: "short",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "𑄻/𑄷/𑄸𑄻𑄼𑄽 BE"},
		{`new Intl.DateTimeFormat("ff-Adlm-u-ca-buddhist", {dateStyle: "short",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "𞥕-𞥑-𞥒𞥕𞥖𞥗 𞤘𞤄"},
		{`new Intl.DateTimeFormat("dz-u-ca-hebrew", {month: "long", timeZone: "UTC"})
		    .formatToParts(Date.UTC(2024, 0, 5)).map(p => p.type + "=" + p.value).join("|")`,
			"literal=སྤྱི་|month=Tevet"},
		{`new Intl.DateTimeFormat("en-u-ca-chinese", {dateStyle: "full", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`,
			"Friday, Eleventh Month 24, 2023(gui-mao)"},
		{`new Intl.DateTimeFormat("ja-u-ca-japanese", {dateStyle: "long",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "令和6年1月5日"},
		{`new Intl.DateTimeFormat("fa-u-ca-persian", {dateStyle: "long",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "۱۵ دی ۱۴۰۲"},
		{`new Intl.DateTimeFormat("en-u-ca-coptic", {dateStyle: "long",
		    timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`, "Kiahk 26, 1740 AM"},
		{`new Intl.DateTimeFormat("en-u-ca-indian", {year: "numeric",
		    month: "long", day: "numeric", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "Pausa 15, 1945 Śaka"},
		{`new Intl.DateTimeFormat("he-u-ca-hebrew", {dateStyle: "full", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "יום שישי, כ״ד בטבת תשפ״ד"},
		{`new Intl.DateTimeFormat("fi-u-ca-buddhist", {dateStyle: "full", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "perjantai 5. tammikuuta 2567 BE"},
		{`new Intl.DateTimeFormat("mn-u-ca-buddhist", {dateStyle: "full", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "BE 2567 оны нэгдүгээр сарын 5. Баасан гараг"},
		{`new Intl.DateTimeFormat("eu-u-ca-coptic", {year: "numeric", month: "short",
		    day: "numeric", timeZone: "UTC"}).format(Date.UTC(2024, 0, 5))`,
			"1740(e)ko Kiahkk 26"},
		{`new Intl.DateTimeFormat("ku-u-ca-indian", {dateStyle: "long", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "Śaka 15ê Pausaa 1945an"},
		{`new Intl.DateTimeFormat("haw-u-ca-buddhist", {dateStyle: "short", timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "5/i/67 BE"},
		{`new Intl.DateTimeFormat("en-u-ca-hebrew", {timeZone: "UTC"})
		    .resolvedOptions().calendar`, "hebrew"},
		{`new Intl.DateTimeFormat("en", {calendar: "islamic"})
		    .resolvedOptions().calendar`, "islamic-civil"},
		{`Intl.supportedValuesOf("calendar").includes("islamic")`, "false"},
		// resolvedOptions reports the fields of the pattern chosen, not the
		// letters of its literals: "MMMM 'de' y" has no day.
		{`String(new Intl.DateTimeFormat("pt", {year: "numeric", month: "long"})
		    .resolvedOptions().day)`, "undefined"},
		{`new Intl.DateTimeFormat("ja", {month: "short"}).resolvedOptions().month`, "numeric"},
		// An hourCycle that is the tag's own leaves it in the locale.
		{`new Intl.DateTimeFormat("en-u-hc-h23", {hourCycle: "h23"})
		    .resolvedOptions().locale`, "en-u-hc-h23"},
		{`(() => {
		    const zones = Intl.supportedValuesOf("timeZone");
		    return zones.includes("UTC") && zones.includes("America/New_York") &&
		      zones.every((zone, i) => i === 0 || zones[i - 1] < zone);
		  })()`, "true"},
		{`new Intl.DateTimeFormat("ja", {hour: "numeric", hour12: true})
		    .resolvedOptions().hourCycle`, "h11"},
		{`new Intl.DateTimeFormat("ja", {hour: "numeric", minute: "2-digit",
		    hour12: true, timeZone: "UTC"}).format(Date.UTC(2000, 1, 29))`, "午前0:00"},
		{`(() => {
		    const era = (calendar, year) => {
		      const date = new Date(0); date.setUTCFullYear(year, 5, 15);
		      return new Intl.DateTimeFormat("en", {calendar, era: "long",
		        year: "numeric", timeZone: "UTC"}).formatToParts(date)
		        .find(p => p.type === "era").value;
		    };
		    return ["islamic-civil", "islamic-tbla", "islamic-umalqura"]
		      .map(c => [era(c, 600), era(c, 2025)].join(",")).join("|");
		  })()`, "Before Hijrah,Anno Hegirae|Before Hijrah,Anno Hegirae|" +
			// CLDR 48.2 gives the Islamic calendars an era before the
			// Hijrah; Node writes a year before it as a negative year of
			// Anno Hegirae (go-intl's IslamicEras, WithNodeQuirks).
			"Before Hijrah,Anno Hegirae"},
		{`(() => {
		    const f = new Intl.DateTimeFormat("en", {calendar: "ethiopic",
		      era: "long", year: "numeric", timeZone: "UTC"});
		    return [-6000, 0, 2025].map(year => {
		      const date = new Date(0); date.setUTCFullYear(year, 5, 15);
		      return f.formatToParts(date).find(p => p.type === "era").value;
		    }).join(",");
		  })()`, "AA,AA,AM"},
		{`["chinese", "dangi"].map(calendar =>
		    new Intl.DateTimeFormat("en", {calendar, era: "long", year: "numeric"})
		      .formatToParts(Date.UTC(2025, 5, 15)).some(p => p.type === "era"))
		    .join()`, "false,false"},
		// A lunisolar year is named rather than numbered, and has a month
		// said twice in the years that need one.
		{`new Intl.DateTimeFormat("zh-u-ca-chinese", {year: "numeric"})
		    .formatToParts(Date.UTC(2024, 5, 1)).map(p => p.type + "=" + p.value).join()`,
			"relatedYear=2024,yearName=甲辰,literal=年"},
		{`new Intl.DateTimeFormat("zh-u-ca-chinese", {month: "long", day: "numeric",
		    timeZone: "UTC"}).format(Date.UTC(2020, 4, 23))`, "闰四月1日"},

		// Which form a count takes, which is arithmetic in every language and
		// different arithmetic in each.
		{`["en","ru","pl","ar","cy"].map(l =>
		    [0,1,2,5,21].map(n => new Intl.PluralRules(l).select(n)).join(",")).join(" | ")`,
			"other,one,other,other,other | many,one,few,many,one | " +
				"many,one,few,many,many | zero,one,two,few,many | zero,one,two,other,other"},
		{`new Intl.PluralRules("en", {type: "ordinal"}).select(22)`, "two"},
		{`["standard", "compact"].map(notation =>
		    [1e6, 1.5e6, 1e-6, 999949].map(value =>
		      new Intl.PluralRules("fr", {notation}).select(value)).join(",")).join(" | ")`,
			"many,other,one,other | many,many,one,many"},

		// Lists and times gone by.
		{`new Intl.ListFormat("en").format(["a", "b", "c"])`, "a, b, and c"},
		{`new Intl.ListFormat("de").format(["a", "b", "c"])`, "a, b und c"},
		{`new Intl.RelativeTimeFormat("en", {numeric: "auto"}).format(-1, "day")`, "yesterday"},
		{`new Intl.RelativeTimeFormat("ru").format(3, "day")`, "через 3 дня"},
		{`new Intl.RelativeTimeFormat("ru").format(5, "day")`, "через 5 дней"},

		// The methods on the values go through the same thing.
		{`(1234.5).toLocaleString("de-DE")`, "1.234,5"},
		{`(1234567890123456789012345678901234567890n).toLocaleString("en")`,
			"1,234,567,890,123,456,789,012,345,678,901,234,567,890"},
		{`new Temporal.Duration(1, 2).toLocaleString("ar", {style: "long"})`,
			"سنة وشهران"},
		{`new Temporal.Duration(1, 2, 0, 4).toLocaleString("ar-BH", {style: "long"})`,
			"سنة، وشهران، و٤ أيام"},
		{`new Temporal.Duration(1, 2).toLocaleString("lkt", {style: "long"})`,
			"1 year, 2 months"},
		{`JSON.stringify([Intl.DurationFormat.supportedLocalesOf("lkt"),
			new Intl.DurationFormat("lkt").resolvedOptions().locale])`,
			`[[],"en-US"]`},
		{`JSON.stringify(Intl.DurationFormat.supportedLocalesOf(["en-US", "zxx"]))`,
			`["en-US"]`},
		{`new Date(Date.UTC(2024, 0, 5, 15, 4, 5)).toLocaleDateString("en", {timeZone: "UTC"})`,
			"1/5/2024"},

		// Time zones, which are the operating system's to know and this to
		// write: a zone with names of its own, one on the three-quarter hour,
		// and one whose summer is in January.
		{`new Intl.DateTimeFormat("en", {timeZone: "America/New_York", dateStyle: "medium",
		    timeStyle: "short"}).format(Date.UTC(2024, 6, 20, 15, 4))`,
			"Jul 20, 2024, 11:04 AM"},
		{`new Intl.DateTimeFormat("en", {timeZone: "America/New_York", hour: "numeric",
		    timeZoneName: "short"}).format(Date.UTC(2024, 6, 20, 15, 4))`, "11 AM EDT"},
		{`new Intl.DateTimeFormat("en", {timeZone: "America/New_York", hour: "numeric",
		    timeZoneName: "long"}).format(Date.UTC(2024, 0, 20, 15, 4))`,
			"10 AM Eastern Standard Time"},
		{`["GMT", "Etc/GMT", "Greenwich", "Etc/Greenwich", "Etc/GMT0",
		    "Etc/GMT+0", "Etc/GMT-0"].map(timeZone =>
		    new Intl.DateTimeFormat("en", {timeZone, timeZoneName: "long", hour: "numeric"})
		      .formatToParts(0).find(p => p.type === "timeZoneName").value).join("|")`,
			"Coordinated Universal Time|Coordinated Universal Time|" +
				"Greenwich Mean Time|Greenwich Mean Time|Greenwich Mean Time|" +
				"Greenwich Mean Time|Greenwich Mean Time"},
		// Before standard time, some zones were an offset down to the second.
		// Paris used local mean time, nine minutes and twenty-one seconds east
		// of Greenwich, at the start of 1900.
		{`new Intl.DateTimeFormat("en", {timeZone: "Europe/Paris", timeZoneName: "shortOffset"})
		    .formatToParts(Date.UTC(1900, 0, 1)).find(p => p.type === "timeZoneName").value`,
			"GMT+0:09:21"},
		{`new Intl.DateTimeFormat("en", {timeZone: "Europe/Paris", timeZoneName: "longOffset"})
		    .formatToParts(Date.UTC(1900, 0, 1)).find(p => p.type === "timeZoneName").value`,
			"GMT+00:09:21"},
		{`new Intl.DateTimeFormat("fr", {timeZone: "Europe/Paris", timeZoneName: "longOffset"})
		    .formatToParts(Date.UTC(1900, 0, 1)).find(p => p.type === "timeZoneName").value`,
			"UTC+00:09:21"},
		{`new Intl.DateTimeFormat("en", {timeZone: "+00:00", timeZoneName: "short",
		    hour: "numeric"}).formatToParts(0).find(p => p.type === "timeZoneName").value`,
			"GMT"},
		{`new Intl.DateTimeFormat("af", {timeZone: "Africa/Abidjan",
		    timeZoneName: "short"}).formatToParts(Date.UTC(2024, 0, 15))
		    .find(p => p.type === "timeZoneName").value`, "GMT+0"},
		{`["shortOffset", "longOffset", "shortGeneric", "longGeneric"].map(style =>
		    new Intl.DateTimeFormat("en", {timeZone: "UTC", timeZoneName: style})
		      .formatToParts(0).find(p => p.type === "timeZoneName").value).join("|")`,
			"GMT+0|GMT+00:00|GMT+0|GMT+00:00"},
		{`new Intl.DateTimeFormat("bs-Cyrl", {timeZone: "UTC",
		    timeZoneName: "longOffset"}).formatToParts(0)
		    .find(p => p.type === "timeZoneName").value`, "GMT+00:00"},
		{`new Intl.DateTimeFormat("en", {timeZone: "UTC", year: "numeric",
		    month: "long", day: "numeric", hour: "numeric", minute: "numeric"})
		    .format(Date.UTC(2024, 0, 15, 12, 34))`,
			"January 15, 2024 at 12:34 PM"},
		// A Temporal value is written with the pattern a Date is for the same
		// options, "hh:mm a"; Node regenerates it without the hour's width,
		// "7:34 AM" (go-intl's TemporalFormats, WithNodeQuirks).
		{`new Intl.DateTimeFormat("en", {timeZone: "America/New_York",
		    hour: "2-digit", minute: "2-digit"})
		    .format(Temporal.Instant.from("2024-01-15T12:34:56Z"))`, "07:34 AM"},
		{`Temporal.Instant.from("2024-01-15T12:34:56Z").toLocaleString("en", {
		    timeZone: "America/New_York", hour: "2-digit", minute: "2-digit"})`,
			"07:34 AM"},
		{`[Date.UTC(1971, 9, 31, 1, 59, 59, 999), Date.UTC(1971, 9, 31, 2)]
		    .map(when => new Intl.DateTimeFormat("en", {timeZone: "Europe/London",
		      timeZoneName: "long"}).formatToParts(when)
		      .find(p => p.type === "timeZoneName").value).join("|")`,
			"GMT+01:00|Greenwich Mean Time"},
		{`[Date.UTC(1976, 8, 25, 23, 59, 59, 999), Date.UTC(1976, 8, 26)]
		    .map(when => new Intl.DateTimeFormat("en", {timeZone: "Europe/Lisbon",
		      timeZoneName: "long"}).formatToParts(when)
		      .find(p => p.type === "timeZoneName").value).join("|")`,
			"Central European Standard Time|Western European Standard Time"},
		{`new Intl.DateTimeFormat("de", {timeZone: "America/New_York",
		    timeZoneName: "longGeneric"}).formatToParts(Date.UTC(2025, 0, 15))
		    .find(p => p.type === "timeZoneName").value`,
			"Nordamerikanische Ostküstenzeit"},
		{`new Intl.DateTimeFormat("en", {timeZone: "Asia/Almaty",
		    timeZoneName: "longGeneric"}).formatToParts(Date.UTC(2025, 0, 15))
		    .find(p => p.type === "timeZoneName").value`,
			"Kazakhstan Time"},
		{`[1980, 1985, 1991].map(year => new Intl.DateTimeFormat("en", {
		    timeZone: "Asia/Tehran", timeZoneName: "longGeneric"})
		    .formatToParts(Date.UTC(year, 0, 15))
		    .find(p => p.type === "timeZoneName").value).join("|")`,
			"Iran Time|Iran Standard Time|Iran Time"},
		{`[1979, 1980].map(year => new Intl.DateTimeFormat("de", {
		    timeZone: "Europe/Paris", timeZoneName: "longGeneric"})
		    .formatToParts(Date.UTC(year, 6, 15))
		    .find(p => p.type === "timeZoneName").value).join("|")`,
			"Mitteleuropäische Zeit (Frankreich)|Mitteleuropäische Zeit"},
		{`[2010, 2015].map(year => new Intl.DateTimeFormat("ar", {
		    timeZone: "Europe/Kyiv", timeZoneName: "longGeneric"})
		    .formatToParts(Date.UTC(year, 6, 15))
		    .find(p => p.type === "timeZoneName").value).join("|")`,
			"توقيت شرق أوروبا|توقيت شرق أوروبا (كييف)"},
		// Manaus also checks that a short form with zero minutes still keeps
		// its seconds rather than choosing the whole-hour template.
		{`new Intl.DateTimeFormat("en", {timeZone: "America/Manaus", timeZoneName: "shortOffset"})
		    .formatToParts(Date.UTC(1900, 0, 1)).find(p => p.type === "timeZoneName").value`,
			"GMT-4:00:04"},
		{`new Intl.DateTimeFormat("en", {timeZone: "Pacific/Chatham", timeStyle: "short",
		    hour12: false}).format(Date.UTC(2024, 6, 20, 0, 0))`, "12:45"},
		{`new Intl.DateTimeFormat("en", {timeZone: "Australia/Sydney", dateStyle: "short",
		    timeStyle: "short"}).format(Date.UTC(2024, 0, 20, 15, 4))`, "1/21/24, 2:04 AM"},
		{`new Intl.DateTimeFormat("en", {timeZone: "america/new_york"}).resolvedOptions().timeZone`,
			"America/New_York"},
		{`try { new Intl.DateTimeFormat("en", {timeZone: "Mars/Olympus"}) }
		  catch (e) { e.constructor.name }`, "RangeError"},

		// Sorting, which is a language's own business: Swedish puts å, ä and ö
		// after z, Czech treats ch as a letter between h and i, Danish writes
		// å as aa and sorts it accordingly, and German does none of that.
		{`["z", "ä", "a", "ö"].sort(new Intl.Collator("sv").compare).join()`, "a,z,ä,ö"},
		{`["z", "ä", "a", "ö"].sort(new Intl.Collator("de").compare).join()`, "a,ä,ö,z"},
		{`["chleba", "cukr", "hora"].sort(new Intl.Collator("cs").compare).join()`,
			"cukr,hora,chleba"},
		{`["chleba", "cukr", "hora"].sort(new Intl.Collator("en").compare).join()`,
			"chleba,cukr,hora"},
		{`["aardvark", "zebra", "ångström"].sort(new Intl.Collator("da").compare).join()`,
			"zebra,ångström,aardvark"},
		// A ligature sorts as what it is made of, and an accent counts for
		// less than a letter.
		{`["œuvre", "Öl", "ovum"].sort(new Intl.Collator("en").compare).join()`,
			"œuvre,Öl,ovum"},
		{`new Intl.Collator("en").compare("résumé", "resumes")`, "-1"},

		// A run of digits as a number, and a letter without its
		// accent when that is what was asked for.
		{`["file10", "file9", "file1"].sort(new Intl.Collator("en", {numeric: true}).compare).join()`,
			"file1,file9,file10"},
		{`"résumé".localeCompare("resume", "en", {sensitivity: "base"})`, "0"},
		{`new Intl.Collator("de", {usage: "search", sensitivity: "case"})
		    .compare("Aã", "Aa")`, "0"},
		{`["AE", "Ä"].sort(new Intl.Collator("de", {usage: "search"}).compare).join()`,
			"AE,Ä"},
		{`new Intl.Collator("de-u-co-phonebk", {collation: "eor"})
		    .resolvedOptions().collation`, "eor"},
		{`["z", "ä"].sort(new Intl.Collator("sv", {collation: "eor"}).compare).join()`,
			"ä,z"},
		{`["一", "丁", "阿", "八", "中", "𠀀", "A", "α", "가", "あ"]
		    .sort(new Intl.Collator("zh").compare).join(" ")`,
			"阿 八 丁 一 中 𠀀 A α 가 あ"},
		{`["一", "丁", "阿", "八", "中", "𠀀", "A", "α", "가", "あ"]
		    .sort(new Intl.Collator("zh-Hant").compare).join(" ")`,
			"一 丁 八 中 阿 𠀀 A α 가 あ"},
		{`["一", "丁", "阿", "八", "中", "𠀀", "A", "α", "가", "あ"]
		    .sort(new Intl.Collator("ja").compare).join(" ")`,
			"A あ 阿 一 中 丁 八 𠀀 α 가"},
		{`["一", "丁", "阿", "八", "中", "𠀀", "A", "α", "가", "あ"]
		    .sort(new Intl.Collator("ko").compare).join(" ")`,
			"가 阿 一 丁 中 八 𠀀 A α あ"},
		{`[new Intl.Collator("zh").resolvedOptions().collation,
		    new Intl.Collator("zh-Hant").resolvedOptions().collation].join(",")`,
			"pinyin,stroke"},
		{`["a", "ä", "â", "à", "ǎ", "á", "ā"]
		    .sort(new Intl.Collator("zh", {sensitivity: "accent"}).compare).join("")`,
			"āáǎàaâä"},
		{`["ürün", "uzun", "ışık", "iyi", "İstanbul", "izmir", "çay", "civciv", "şeker", "sen"]
		    .sort(new Intl.Collator("tr").compare).join("|")`,
			"civciv|çay|ışık|İstanbul|iyi|izmir|sen|şeker|uzun|ürün"},
		{`["base", "accent", "case", "variant"].map(sensitivity => {
		    const c = new Intl.Collator("tr", {sensitivity});
		    return [c.compare("I", "ı"), c.compare("I", "i"),
		      c.compare("İ", "i"), c.compare("ı", "i"), c.compare("İ", "I")].join("");
		  }).join("|")`, "0-10-11|0-10-11|1-11-11|1-11-11"},
		{`["file1", "file-1", "file 1"].sort(new Intl.Collator("th").compare).join("|")`,
			"file1|file-1|file 1"},
		{`"a".localeCompare("b")`, "-1"},

		// What things are called in the language requested.
		{`new Intl.DisplayNames("en", {type: "region"}).of("FR")`, "France"},
		{`new Intl.DisplayNames("en", {type: "language"}).of("de-AT")`, "Austrian German"},
		{`new Intl.DisplayNames("en", {type: "currency"}).of("EUR")`, "Euro"},
		{`new Intl.DisplayNames("fr", {type: "region"}).of("DE")`, "Allemagne"},
		{`new Intl.DisplayNames("en", {type: "region", fallback: "none"}).of("QQ")`,
			"undefined"},
		{`new Intl.DisplayNames("en", {type: "region"}).of("QQ")`, "QQ"},

		// What it says about itself, which is how a program can tell what it
		// got: a locale it has data for, or the one it formats in when it is
		// not told which.
		{`new Intl.NumberFormat("de-DE").resolvedOptions().locale`, "de-DE"},
		{`new Intl.NumberFormat("xx-YY").resolvedOptions().locale ===
		    new Intl.NumberFormat().resolvedOptions().locale`, "true"},
		{`Intl.NumberFormat.supportedLocalesOf(["de", "xx"]).join()`, "de"},
		{`Intl.getCanonicalLocales(["EN-us", "zh-hant-tw"]).join()`, "en-US,zh-Hant-TW"},
		// Replacements may cover a whole language-and-variant tag, a transform
		// field, or a Unicode setting such as a retired time-zone code.
		{`Intl.getCanonicalLocales("hy-arevmda")[0]`, "hyw"},
		{`Intl.getCanonicalLocales("und-Latn-t-und-hani-m0-names")[0]`,
			"und-Latn-t-und-hani-m0-prprname"},
		{`["cnckg", "eire", "est", "gmt0", "uct", "zulu"].map(tz =>
		    Intl.getCanonicalLocales("und-u-tz-" + tz)[0]).join()`,
			"und-u-tz-cnsha,und-u-tz-iedub,und-u-tz-papty,und-u-tz-gmt,und-u-tz-utc,und-u-tz-utc"},
		// An underscore is not a hyphen, and a tag written with one is not a
		// tag.
		{`try { Intl.getCanonicalLocales("de_de") } catch (e) { e.constructor.name }`,
			"RangeError"},

		// Where a text may be broken, which is what a program counting
		// characters or selecting a word has to know: an accent written apart
		// belongs to its letter, a family emoji is one character, an
		// apostrophe stands inside a word, and a full stop is not always the
		// end of a sentence.
		{`[...new Intl.Segmenter("en").segment("e\u0301clair")].map(s => s.segment).join("|")`,
			"e\u0301|c|l|a|i|r"},
		{`[...new Intl.Segmenter("en").segment("\u{1f468}\u200d\u{1f469}\u200d\u{1f467}")]
		    .length`, "1"},
		{`"\u{1f468}\u200d\u{1f469}\u200d\u{1f467}".length`, "8"},
		{`[...new Intl.Segmenter("en", {granularity: "word"}).segment("can't stop, won't stop")]
		    .filter(s => s.isWordLike).map(s => s.segment).join("|")`, "can't|stop|won't|stop"},
		{`[...new Intl.Segmenter("en", {granularity: "word"}).segment("3.14 and 1,000")]
		    .map(s => s.segment).join("|")`, "3.14| |and| |1,000"},
		{`[...new Intl.Segmenter("ja", {granularity: "word"})
		    .segment("日本語のテキストです")].map(s => s.segment).join("|")`,
			"日本語|の|テキスト|です"},
		{`[...new Intl.Segmenter("en", {granularity: "sentence"})
		    .segment("It is 3.14 exactly. Yes!")].map(s => s.segment).join("|")`,
			"It is 3.14 exactly. |Yes!"},
		{`JSON.stringify(new Intl.Segmenter("en", {granularity: "word"})
		    .segment("hello world").containing(7))`,
			`{"segment":"world","index":6,"input":"hello world","isWordLike":true}`},
		{`new Intl.Segmenter("en", {granularity: "word"}).segment("hi").containing(9)`,
			"undefined"},
		{`new Intl.Segmenter("en", {granularity: "sentence"}).resolvedOptions().granularity`,
			"sentence"},

		// How long something took, which is a list of measurements or a
		// reading of a clock.
		{`new Intl.DurationFormat("en").format({hours: 1, minutes: 46, seconds: 40})`,
			"1 hr, 46 min, 40 sec"},
		{`new Intl.DurationFormat("en", {style: "long"})
		    .format({years: 1, months: 2, days: 3})`, "1 year, 2 months, 3 days"},
		{`new Intl.DurationFormat("en", {style: "digital"})
		    .format({hours: 1, minutes: 46, seconds: 40})`, "1:46:40"},
		{`new Intl.DurationFormat("en", {style: "digital"})
		    .format({seconds: 1, milliseconds: 500})`, "0:00:01.5"},
		{`new Intl.DurationFormat("fr", {style: "long"})
		    .format({hours: 1, minutes: 46})`, "1\u00a0heure et 46 minutes"},

		// And the parts, for a program that lays them out itself.
		{`JSON.stringify(new Intl.NumberFormat("en", {style: "currency", currency: "EUR"})
		    .formatToParts(1234.5))`,
			`[{"type":"currency","value":"€"},{"type":"integer","value":"1"},` +
				`{"type":"group","value":","},{"type":"integer","value":"234"},` +
				`{"type":"decimal","value":"."},{"type":"fraction","value":"50"}]`},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

func TestIntlNodeQuirks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithNodeQuirks())
	defer rt.Close()

	const source = `(() => {
		const era = (calendar, year) => {
			const date = new Date(0); date.setUTCFullYear(year, 5, 15);
			return new Intl.DateTimeFormat("en", {calendar, era: "long",
				year: "numeric", timeZone: "UTC"}).formatToParts(date)
				.find(p => p.type === "era").value;
		};
		return ["islamic-civil", "islamic-tbla", "islamic-umalqura"]
			.map(c => [era(c, 600), era(c, 2025)].join(",")).join("|");
	})()`
	want := "Anno Hegirae,Anno Hegirae|Anno Hegirae,Anno Hegirae|" +
		"Anno Hegirae,Anno Hegirae"
	if got := evalString(t, rt, source); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	const japaneseClock = `[
		new Intl.DateTimeFormat("ja", {hour: "numeric", hour12: true})
			.resolvedOptions().hourCycle,
		new Intl.DateTimeFormat("ja", {hour: "numeric", minute: "2-digit",
			hour12: true, timeZone: "UTC"}).format(Date.UTC(2000, 1, 29))
	].join("|")`
	if got, want := evalString(t, rt, japaneseClock), "h12|午前12:00"; got != want {
		t.Fatalf("Japanese clock: got %q, want %q", got, want)
	}

	// Node's formats for Temporal values keep neither the hour's width nor
	// the hour cycle asked for, and it reads a plain value in the zone.
	for _, c := range []struct{ source, want string }{
		{`Temporal.Instant.from("2024-01-15T12:34:56Z").toLocaleString("en", {
			timeZone: "America/New_York", hour: "2-digit", minute: "2-digit"})`, "7:34 AM"},
		{`new Temporal.ZonedDateTime(0n, "UTC").toLocaleString("en", {hour12: false})`,
			"1/1/1970, 12:00:00 AM UTC"},
		{`new Temporal.PlainDate(2011, 12, 30).toLocaleString("en-US", {timeZone: "Pacific/Apia"})`,
			"12/31/2011"},
		{`new Intl.DateTimeFormat("en", {calendar: "islamic"}).resolvedOptions().calendar`, "islamic"},
		{`new Intl.DateTimeFormat("pt", {year: "numeric", month: "long"}).resolvedOptions().day`, "numeric"},
		{`new Intl.DateTimeFormat("en-u-hc-h23", {hourCycle: "h23"}).resolvedOptions().locale`, "en"},
	} {
		if got := evalString(t, rt, c.source); got != c.want {
			t.Errorf("%s: got %q, want %q", c.source, got, c.want)
		}
	}
}

// Intl is built the first time it is looked at, which nothing but the property
// descriptor can tell.
func TestIntlIsBuiltWhenAskedFor(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`typeof Intl`, "object"},
		{`Intl.NumberFormat === Intl.NumberFormat`, "true"},
		// A host can put its own there instead.
		{`globalThis.Intl = {mine: true}; Intl.mine`, "true"},
		{`globalThis.Intl = 5; typeof Intl`, "number"},
		{`delete globalThis.Intl; typeof Intl`, "undefined"},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

func TestIntlLocale(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`new Intl.Locale("EN-us").toString()`, "en-US"},
		{`["kb", "kc", "kh", "kk", "kn", "rg", "sd", "aa"].map(key =>
		    new Intl.Locale("en-u-" + key + "-yes").toString()).join("|")`,
			"en-u-kb|en-u-kc|en-u-kh|en-u-kk|en-u-kn|" +
				"en-u-rg-yes|en-u-sd-yes|en-u-aa-yes"},
		{`new Intl.Locale("de-latn-de-fonipa-1996-u-ca-gregory-co-phonebk-hc-h23-kf-true-kn-false-nu-latn").baseName`,
			"de-Latn-DE-1996-fonipa"},
		{`let l = new Intl.Locale("en", {script: "cyrl", region: "gb", variants: "fonipa-1996", calendar: "BUDDHIST", numeric: true});
		  [l.language, l.script, l.region, l.variants, l.calendar, l.numeric, l.toString()].join("|")`,
			"en|Cyrl|GB|1996-fonipa|buddhist|true|en-Cyrl-GB-1996-fonipa-u-ca-buddhist-kn"},
		{`new Intl.Locale("en").maximize().toString()`, "en-Latn-US"},
		{`new Intl.Locale("en-Latn-GB").minimize().toString()`, "en-GB"},
		{`new Intl.Locale("und-Thai").maximize().toString()`, "th-Thai-TH"},
		{`JSON.stringify(new Intl.Locale("en-US").getWeekInfo())`, `{"firstDay":7,"weekend":[6,7]}`},
		{`new Intl.Locale("ar").getTextInfo().direction`, "rtl"},
		{`new Intl.Locale("zh-Hans").getCollations().join(",")`, "emoji,eor,pinyin,stroke,unihan,zhuyin"},
		{`new Intl.Locale("zh-Latn").getCollations().join(",")`, "emoji,eor"},
		{`new Intl.Locale("ar-EG").getNumberingSystems()[0]`, "arab"},
		{`new Intl.Locale("ar-Latn-EG").getNumberingSystems()[0]`, "latn"},
		{`String(new Intl.Locale("en").getTimeZones())`, "undefined"},
		{`JSON.stringify(new Intl.Locale("en-QQ").getTimeZones())`, `[]`},
		{`new Intl.NumberFormat(new Intl.Locale("en-u-nu-arab")).resolvedOptions().locale`, "en-u-nu-arab"},
		{`class L extends Intl.Locale { toString() { throw new Error("unused") } }
		  Intl.getCanonicalLocales(new L("fr-u-ca-gregory"))[0]`, "fr-u-ca-gregory"},
		{`try { Intl.Locale("en") } catch (e) { e.name }`, "TypeError"},
		{`try { new Intl.Locale("bad_tag", null) } catch (e) { e.name }`, "TypeError"},
		{`try { Intl.Locale.prototype.maximize.call({}) } catch (e) { e.name }`, "TypeError"},
	}
	for _, tc := range cases {
		checkEval(t, tc.src, tc.want)
	}
}

// The language a script means when it does not say which, which is the
// machine's unless the host says otherwise.
func TestDefaultLocale(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithLocale("de-DE"))
	defer rt.Close()

	for _, tc := range []struct{ src, want string }{
		{`new Intl.DateTimeFormat().resolvedOptions().locale`, "de-DE"},
		{`new Intl.NumberFormat().format(1234.5)`, "1.234,5"},
		{`new Intl.DateTimeFormat(undefined, {timeZone: "UTC"})
		    .format(Date.UTC(2024, 0, 5))`, "5.1.2024"},
		{`new Date(Date.UTC(2024, 0, 5)).toLocaleDateString(undefined,
		    {timeZone: "UTC", dateStyle: "full"})`, "Freitag, 5. Januar 2024"},
		// A language nothing is known about is answered with this one, which
		// is what a program that asked for it would be answered with anyway.
		{`new Intl.NumberFormat("xx-YY").resolvedOptions().locale`, "de-DE"},
	} {
		v, err := rt.Eval(tc.src)
		if err != nil {
			t.Errorf("%s: %v", tc.src, err)
			continue
		}
		if got := v.String(); got != tc.want {
			t.Errorf("%s\n got  %q\n want %q", tc.src, got, tc.want)
		}
	}

	// And it can be changed while the runtime runs.
	rt.SetLocale("fr-FR")
	if got := rt.Locale(); got != "fr-FR" {
		t.Errorf("Locale() = %q, want fr-FR", got)
	}
	v, err := rt.Eval(`new Intl.NumberFormat().format(1234.5)`)
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String(); got != "1 234,5" {
		t.Errorf("after SetLocale: %q", got)
	}
}

// A date written out ends with the name of the zone it is written in, in the
// language the runtime formats in -- which is what V8 does, and the only part
// of Date.prototype.toString that is not fixed by the specification.
func TestDateStringsNameTheZone(t *testing.T) {
	t.Parallel()
	when := float64(1704412800000) // 2024-01-05T00:00:00Z
	summer := float64(1720137600000)

	for _, tc := range []struct{ locale, zone, want, inSummer string }{
		{"en-US", "America/New_York",
			"Thu Jan 04 2024 19:00:00 GMT-0500 (Eastern Standard Time)",
			"Thu Jul 04 2024 20:00:00 GMT-0400 (Eastern Daylight Time)"},
		{"de-DE", "Europe/Berlin",
			"Fri Jan 05 2024 01:00:00 GMT+0100 (Mitteleuropäische Normalzeit)",
			"Fri Jul 05 2024 02:00:00 GMT+0200 (Mitteleuropäische Sommerzeit)"},
		{"ja-JP", "Asia/Tokyo",
			"Fri Jan 05 2024 09:00:00 GMT+0900 (日本標準時)",
			"Fri Jul 05 2024 09:00:00 GMT+0900 (日本標準時)"},
		// Greenwich itself, and a zone that is nothing but an offset from it,
		// which is written the way the language writes an offset.
		{"en-US", "UTC",
			"Fri Jan 05 2024 00:00:00 GMT+0000 (Coordinated Universal Time)",
			"Fri Jul 05 2024 00:00:00 GMT+0000 (Coordinated Universal Time)"},
		{"en-US", "GMT",
			"Fri Jan 05 2024 00:00:00 GMT+0000 (Greenwich Mean Time)",
			"Fri Jul 05 2024 00:00:00 GMT+0000 (Greenwich Mean Time)"},
		{"de-DE", "Etc/GMT",
			"Fri Jan 05 2024 00:00:00 GMT+0000 (Mittlere Greenwich-Zeit)",
			"Fri Jul 05 2024 00:00:00 GMT+0000 (Mittlere Greenwich-Zeit)"},
		{"fr-FR", "Greenwich",
			"Fri Jan 05 2024 00:00:00 GMT+0000 (heure moyenne de Greenwich)",
			"Fri Jul 05 2024 00:00:00 GMT+0000 (heure moyenne de Greenwich)"},
		{"ja-JP", "Etc/Greenwich",
			"Fri Jan 05 2024 00:00:00 GMT+0000 (グリニッジ標準時)",
			"Fri Jul 05 2024 00:00:00 GMT+0000 (グリニッジ標準時)"},
		{"en-US", "GMT0",
			"Fri Jan 05 2024 00:00:00 GMT+0000 (Greenwich Mean Time)",
			"Fri Jul 05 2024 00:00:00 GMT+0000 (Greenwich Mean Time)"},
		{"en-US", "Etc/GMT+0",
			"Fri Jan 05 2024 00:00:00 GMT+0000 (Greenwich Mean Time)",
			"Fri Jul 05 2024 00:00:00 GMT+0000 (Greenwich Mean Time)"},
		{"en-US", "Etc/UTC",
			"Fri Jan 05 2024 00:00:00 GMT+0000 (Coordinated Universal Time)",
			"Fri Jul 05 2024 00:00:00 GMT+0000 (Coordinated Universal Time)"},
		{"fr-FR", "Etc/GMT+5",
			"Thu Jan 04 2024 19:00:00 GMT-0500 (UTC−05:00)",
			"Thu Jul 04 2024 19:00:00 GMT-0500 (UTC−05:00)"},
		{"fa-IR", "Etc/GMT+5",
			"Thu Jan 04 2024 19:00:00 GMT-0500 (‎−۰۵:۰۰ گرینویچ)",
			"Thu Jul 04 2024 19:00:00 GMT-0500 (‎−۰۵:۰۰ گرینویچ)"},
	} {
		zone, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Skipf("no zone files: %v", err)
		}
		rt := quickjs.New(quickjs.WithLocale(tc.locale))
		rt.SetTimeZone(zone)

		for _, when := range []struct {
			at   float64
			want string
		}{{when, tc.want}, {summer, tc.inSummer}} {
			v, err := rt.Eval(`new Date(` + strconv.FormatFloat(when.at, 'f', -1, 64) +
				`).toString()`)
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String(); got != when.want {
				t.Errorf("%s in %s\n got  %q\n want %q",
					tc.locale, tc.zone, got, when.want)
			}
			// toTimeString is the same line without the date, and
			// toDateString the date without the zone.
			v, err = rt.Eval(`new Date(` + strconv.FormatFloat(when.at, 'f', -1, 64) +
				`).toTimeString()`)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := v.String(), when.want[len("Thu Jan 04 2024 "):]; got != want {
				t.Errorf("%s in %s toTimeString\n got  %q\n want %q",
					tc.locale, tc.zone, got, want)
			}
		}
		rt.Close()
	}
}

func TestDateStringsFollowNodeLegacyZoneNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		locale string
		zone   string
		at     int64
		want   string
	}{
		{"en-US", "Europe/Paris", -5363409600000,
			"Wed Jan 15 1800 12:09:21 GMT+0009 (Central European Standard Time)"},
		{"en-US", "Europe/Paris", -5347771200000,
			"Tue Jul 15 1800 12:09:21 GMT+0009 (Central European Summer Time)"},
		{"fr-FR", "Europe/Paris", -5347771200000,
			"Tue Jul 15 1800 12:09:21 GMT+0009 (heure d’été d’Europe centrale)"},
		{"en-US", "America/New_York", -787665600000,
			"Mon Jan 15 1945 08:00:00 GMT-0400 (Eastern Standard Time)"},
		{"en-US", "Europe/Kyiv", -772027200000,
			"Sun Jul 15 1945 15:00:00 GMT+0300 (Eastern European Summer Time)"},
		{"en-US", "Asia/Shanghai", 648043200000,
			"Sun Jul 15 1990 21:00:00 GMT+0900 (China Daylight Time)"},
		// ICU keeps the permanent post-2026 western-Canada offsets classified
		// as daylight time, while Go's zone files classify them as standard.
		{"en-US", "America/Vancouver", 1894708800000,
			"Tue Jan 15 2030 05:00:00 GMT-0700 (Pacific Daylight Time)"},
		// Outside signed-32-bit Unix time V8 chooses the name in an equivalent
		// 2008-2035 year, while retaining the original instant's offset.
		{"en-US", "America/Vancouver", 7259371200000,
			"Wed Jan 15 2200 05:00:00 GMT-0700 (Pacific Daylight Time)"},
		{"en-US", "America/Coyhaique", 1721044800000,
			"Mon Jul 15 2024 08:00:00 GMT-0400 (GMT-03:00)"},
		{"en-US", "Africa/Casablanca", -5363409600000,
			"Wed Jan 15 1800 11:29:40 GMT-0030 (Western European Standard Time)"},
		// Some localized ICU names contain their own opening parenthesis; Node
		// still appends only one final closing parenthesis.
		{"wo", "America/Chicago", 1719792000000,
			"Sun Jun 30 2024 19:00:00 GMT-0500 (CDT (waxtu bëccëgu sàntaraal)"},
	} {
		zone, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Skipf("no zone files: %v", err)
		}
		rt := quickjs.New(quickjs.WithLocale(tc.locale))
		rt.SetTimeZone(zone)
		v, err := rt.Eval(`new Date(` + strconv.FormatInt(tc.at, 10) + `).toString()`)
		if err != nil {
			rt.Close()
			t.Fatal(err)
		}
		if got := v.String(); got != tc.want {
			t.Errorf("%s in %s at %d\n got  %q\n want %q",
				tc.locale, tc.zone, tc.at, got, tc.want)
		}
		v, err = rt.Eval(`new Date(` + strconv.FormatInt(tc.at, 10) + `).toTimeString()`)
		if err != nil {
			rt.Close()
			t.Fatal(err)
		}
		wantTime := tc.want[len("Wed Jan 15 1800 "):]
		if got := v.String(); got != wantTime {
			t.Errorf("%s in %s at %d toTimeString\n got  %q\n want %q",
				tc.locale, tc.zone, tc.at, got, wantTime)
		}
		rt.Close()
	}
}

// A host zone that is one of UTC's links is "UTC" to DateTimeFormat and
// Temporal.Now, the primary identifier ECMA-402 requires and test262's
// resolvedOptions/basic.js checks; a Linux host's /etc/localtime names
// Etc/UTC. Another zone's link keeps its name, as in Node.
func TestLocalZoneNameOfUTCLinks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ zone, want string }{
		{"Etc/UTC", "UTC"},
		{"Etc/GMT", "UTC"},
		{"GMT", "UTC"},
		{"Etc/Universal", "UTC"},
		{"Etc/Zulu", "UTC"},
		{"UCT", "UTC"},
		{"Greenwich", "UTC"},
		{"Etc/GMT+0", "UTC"},
		{"UTC", "UTC"},
		{"Asia/Calcutta", "Asia/Calcutta"},
		{"Etc/GMT+5", "Etc/GMT+5"},
	} {
		zone, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Skipf("no zone files: %v", err)
		}
		rt := quickjs.New()
		rt.SetTimeZone(zone)
		v, err := rt.Eval(`Intl.DateTimeFormat().resolvedOptions().timeZone + " " + Temporal.Now.timeZoneId()`)
		if err != nil {
			t.Fatal(err)
		}
		got := v.String()
		rt.Close()
		if want := tc.want + " " + tc.want; got != want {
			t.Errorf("host zone %s: got %q, want %q", tc.zone, got, want)
		}
	}
}

func TestDateStringsUseBundledRulesForNamedTimeZone(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithLocale("en-US"))
	defer rt.Close()

	// Simulate an older host tzdata release. A named location is resolved from
	// the tzdata bundled with ICU so its offset and localized name stay paired.
	rt.SetTimeZone(time.FixedZone("America/Vancouver", -8*60*60))
	v, err := rt.Eval(`new Date(1894708800000).toString()`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String(), "Tue Jan 15 2030 05:00:00 GMT-0700 (Pacific Daylight Time)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Intl's errors say what Node's say: testdata/intl_errors_node.txt is what
// Node threw for each misuse testdata/intl_errors_node.js makes, as V8 words
// it, and this runs the same script here. No go-intl error, "intl: ...",
// reaches a script.
func TestIntlErrorsMatchNode(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	matchNodeScript(t, rt, "testdata/intl_errors_node")
}

// Intl.Locale answers as Node does: testdata/intl_locale_node.txt is what
// Node answered for each tag and options testdata/intl_locale_node.js tries,
// every getter and method, and WithNodeQuirks answers the same. The
// standards mode differs only where a divergence says, which
// TestIntlLocaleStandard holds.
func TestIntlLocaleMatchesNode(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithNodeQuirks())
	defer rt.Close()
	matchNodeScript(t, rt, "testdata/intl_locale_node")
}

// Where the standards mode answers Intl.Locale otherwise than Node: a key
// with no value, which stands for "true", is the empty string to the getters
// and to getCalendars and the like, where Node answers "true" and ICU's
// "yes" (go-intl's TrueKeywords, test262's
// preferred-from-unicode-extension-true-empty); getTextInfo has no
// direction for a script of none, one unregistered or private use, or a
// language whose script cannot be found, where Node answers "ltr"
// (LeftToRightDirection, test262's script-metadata-rtl-is-unknown and its
// fellows); a subdivision is the region of the hour cycles
// (SubdivisionHourCycles); and the variants getter and option, which Node
// 26 has not implemented. WithNodeQuirks answers as Node does.
func TestIntlLocaleStandard(t *testing.T) {
	t.Parallel()
	const keywords = `[...["ca", "co", "hc", "nu"].map(k => new Intl.Locale("en-u-" + k)).map(l =>
		[l.calendar, l.collation, l.hourCycle, l.numberingSystem].filter(v => v !== undefined)[0]),
		new Intl.Locale("en-u-ca-true").getCalendars(), new Intl.Locale("en-u-co").getCollations(),
		new Intl.Locale("en-u-hc").getHourCycles(), new Intl.Locale("en-u-nu-true").getNumberingSystems()].join("|")`
	const directions = `["und-Zyyy", "en-Brai", "ar-Zxxx", "und-Qaaq", "tlh", "abcdefgh", "en", "ar", "pa-PK", "ur-Aran"]
		.map(t => String(new Intl.Locale(t).getTextInfo().direction)).join()`
	rt := quickjs.New()
	defer rt.Close()
	for _, c := range []struct{ source, want string }{
		{keywords, "|||||||"},
		{directions, "undefined,undefined,undefined,undefined,undefined,undefined,ltr,rtl,rtl,rtl"},
		{`"direction" in new Intl.Locale("tlh").getTextInfo()`, "true"},
		{`new Intl.Locale("en-u-sd-gbeng").getHourCycles().join()`, "h23"},
		{`new Intl.Locale("en-GB-oxendict").variants`, "oxendict"},
		{`new Intl.Locale("en-US", {variants: "fonipa-1996"}).toString()`, "en-US-1996-fonipa"},
	} {
		if got := evalString(t, rt, c.source); got != c.want {
			t.Errorf("%s: got %q, want %q", c.source, got, c.want)
		}
	}
	quirks := quickjs.New(quickjs.WithNodeQuirks())
	defer quirks.Close()
	for _, c := range []struct{ source, want string }{
		{keywords, "true|true|true|true|yes|yes|yes|yes"},
		{directions, "ltr,ltr,ltr,ltr,ltr,ltr,ltr,rtl,rtl,ltr"},
	} {
		if got := evalString(t, quirks, c.source); got != c.want {
			t.Errorf("quirks: %s: got %q, want %q", c.source, got, c.want)
		}
	}
}

// matchNodeScript runs name.js, which writes a line per case with
// console.log, and holds each line to name.txt, what Node wrote.
func matchNodeScript(t *testing.T, rt *quickjs.Runtime, name string) {
	t.Helper()
	script, err := os.ReadFile(name + ".js")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval("var lines = []; globalThis.console = {log(s) { lines.push(s); }};"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(string(script)); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval(`lines.join("\n")`)
	if err != nil {
		t.Fatal(err)
	}

	got := strings.Split(v.String(), "\n")
	expected := strings.Split(strings.TrimRight(strings.ReplaceAll(string(want), "\r\n", "\n"), "\n"), "\n")
	if len(got) != len(expected) {
		t.Fatalf("got %d lines, want %d", len(got), len(expected))
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Errorf("got  %s\nwant %s", got[i], expected[i])
		}
	}
}

// Runtimes on separate goroutines share go-intl's data, which each reads
// on first use; they must agree with one runtime alone. Run under -race,
// as CI does, this is the check that the sharing is safe.
func TestIntlConcurrentRuntimes(t *testing.T) {
	t.Parallel()
	const source = `[
		new Intl.NumberFormat("de", {style: "currency", currency: "EUR"}).format(1234.5),
		new Intl.DateTimeFormat("ja", {dateStyle: "full", timeStyle: "long", timeZone: "Asia/Tokyo"}).format(0),
		["ä", "z", "a"].sort(new Intl.Collator("sv").compare).join(),
		[...new Intl.Segmenter("th", {granularity: "word"}).segment("สวัสดีครับ")].length,
		new Intl.DisplayNames("fr", {type: "region"}).of("DE"),
		new Date(0).toString(),
		Temporal.PlainDate.from("2024-02-29").withCalendar("hebrew").monthCode,
		Temporal.ZonedDateTime.from("2024-03-10T01:30[America/New_York]").add({hours: 1}).toString(),
		"İ".toLocaleLowerCase("tr"),
	].join("|")`
	one := quickjs.New()
	want := evalString(t, one, source)
	one.Close()

	const n = 8
	got := make([]string, n)
	errs := make([]error, n)
	done := make(chan int)
	for i := range n {
		go func() {
			rt := quickjs.New()
			defer rt.Close()
			v, err := rt.Eval(source)
			if err == nil {
				got[i] = v.String()
			}
			errs[i] = err
			done <- i
		}()
	}
	for range n {
		<-done
	}
	for i := range n {
		if errs[i] != nil || got[i] != want {
			t.Errorf("runtime %d: %q, %v; want %q", i, got[i], errs[i], want)
		}
	}
}

// resolvedOptions is go-intl's: a compact number that asks for no digits
// reports roundingPriority "morePrecision", ECMA-402's
// [[ComputedRoundingPriority]], in both modes; and where both kinds of
// digits were settled on, PluralRules reports both in standards mode and
// the significant digits alone under Node's quirks (go-intl's
// PluralRulesDigits), as Node does.
func TestIntlResolvedDigits(t *testing.T) {
	t.Parallel()
	const source = `[
		new Intl.NumberFormat("en", {notation: "compact"}).resolvedOptions().roundingPriority,
		(r => [r.minimumFractionDigits, r.maximumFractionDigits, r.minimumSignificantDigits,
			r.maximumSignificantDigits].join("/"))(
			new Intl.PluralRules("en", {roundingPriority: "morePrecision"}).resolvedOptions()),
	].join(" ")`
	for _, c := range []struct {
		opts []quickjs.Option
		want string
	}{
		{nil, "morePrecision 0/3/1/21"},
		{[]quickjs.Option{quickjs.WithNodeQuirks()}, "morePrecision //1/21"},
	} {
		rt := quickjs.New(c.opts...)
		if got := evalString(t, rt, source); got != c.want {
			t.Errorf("%d options: %q, want %q", len(c.opts), got, c.want)
		}
		rt.Close()
	}
}

// TestLegacyFormatterUnwrap pins ECMA-402's UnwrapNumberFormat and
// UnwrapDateTimeFormat: only the format getter and resolvedOptions follow a
// formatter made without new, and only on an object that inherits from the
// formatter's prototype, asked through [[GetPrototypeOf]]; the messages are
// V8's. formatToParts unwrapped too, and so did an object that merely held
// the symbol (KI-54). The answers are node's.
func TestLegacyFormatterUnwrap(t *testing.T) {
	t.Parallel()
	checkEval(t, `const t = (f) => { try { return f() } catch (e) { return e.constructor.name + ": " + e.message } };
		const out = [];
		for (const C of [Intl.NumberFormat, Intl.DateTimeFormat]) {
			const legacy = Object.create(C.prototype); C.call(legacy);
			const sym = Object.getOwnPropertySymbols(legacy)[0];
			out.push(t(() => typeof C.prototype.resolvedOptions.call(legacy).locale));
			out.push(t(() => typeof Object.getOwnPropertyDescriptor(C.prototype, "format").get.call(legacy)));
			out.push(t(() => C.prototype.formatToParts.call(legacy, 0).length));
			out.push(t(() => C.prototype.resolvedOptions.call({[sym]: new C()}).locale));
			const traps = [];
			const px = new Proxy(legacy, {getPrototypeOf(t) { traps.push("gpo"); return Reflect.getPrototypeOf(t); }});
			out.push(t(() => typeof C.prototype.resolvedOptions.call(px).locale) + " " + traps.join());
		}
		out.join("\n")`, strings.Join([]string{
		"string", "function",
		"TypeError: Method Intl.NumberFormat.prototype.formatToParts called on incompatible receiver #<NumberFormat>",
		"TypeError: Method UnwrapNumberFormat called on incompatible receiver undefined",
		"string gpo",
		"string", "function",
		"TypeError: Method Intl.DateTimeFormat.prototype.formatToParts called on incompatible receiver #<DateTimeFormat>",
		"TypeError: Method UnwrapDateTimeFormat called on incompatible receiver #<Object>",
		"string gpo",
	}, "\n"))
}

// TestIntlSmallDetails pins KI-56's details as V8 has them: DurationFormat
// reads a duration's fields in the order of their names; Collator's compare
// is one function; a unit divided twice is refused as the unit it is; lone
// surrogates compare by code point; supportedLocalesOf with null options
// says so in V8's words. A firstDayOfWeek keyword with no value is "", as
// the standard and test262 have it, and "true" under WithNodeQuirks, as V8
// has it.
func TestIntlSmallDetails(t *testing.T) {
	t.Parallel()
	checkEval(t, `const t = (f) => { try { return f() } catch (e) { return e.constructor.name + ": " + e.message } };
		const out = [];
		{ const log = []; const d = new Proxy({}, {get(o, k) { if (typeof k === "string") log.push(k); }});
		  t(() => new Intl.DurationFormat("en").format(d)); out.push(log.join()); }
		{ const c = new Intl.Collator("en"); out.push(c.compare === c.compare); }
		out.push(t(() => new Intl.NumberFormat("en", {style: "unit", unit: "meter-per-second-per-second"})));
		out.push(["\udc00", "\ud800", "a"].sort(new Intl.Collator("en").compare).map(s => s.charCodeAt(0).toString(16)).join()
			+ " " + new Intl.Collator("en").compare("\ud800", "\ud801"));
		out.push(t(() => Intl.Collator.supportedLocalesOf(["en"], null)));
		out.push(JSON.stringify([new Intl.Locale("en-u-fw").firstDayOfWeek, new Intl.Locale("en-u-kf").caseFirst]));
		out.join("\n")`, strings.Join([]string{
		"days,hours,microseconds,milliseconds,minutes,months,nanoseconds,seconds,weeks,years",
		"true",
		"RangeError: Invalid unit argument for Intl.NumberFormat() 'meter-per-second-per-second'",
		"61,d800,dc00 -1",
		"TypeError: Intl.Collator.supportedLocalesOf called on null or undefined",
		`["",""]`,
	}, "\n"))
	rt := quickjs.New(quickjs.WithNodeQuirks())
	defer rt.Close()
	if got := evalString(t, rt, `JSON.stringify([new Intl.Locale("en-u-fw").firstDayOfWeek,
		new Intl.Locale("en", {firstDayOfWeek: true}).firstDayOfWeek, new Intl.Locale("en-u-kf").caseFirst])`); got != `["true","true",""]` {
		t.Errorf("quirks: %s", got)
	}
}

// DisplayNames names weekOfYear, dayPeriod and timeZoneName, which CLDR files
// as week, dayperiod and zone; and the unknown script "Zzzz" and region "ZZ"
// count as left out when a locale is maximized and minimized, as UTS #35 has
// it. Under WithNodeQuirks, as ICU does, a locale naming all three maximizes
// to itself.
func TestIntlUnknownSubtagsAndFieldNames(t *testing.T) {
	t.Parallel()
	const fields = `["en", "de", "ja"].map(l => { const d = new Intl.DisplayNames(l, {type: "dateTimeField"});
		return [d.of("weekOfYear"), d.of("dayPeriod"), d.of("timeZoneName")].join() }).join("|")`
	checkEval(t, fields, "week,AM/PM,time zone|Woche,Tageshälfte,Zeitzone|週,午前/午後,タイムゾーン")
	const likely = `["und-Zzzz-ZZ", "en-Zzzz-US", "sr-Zzzz-ME", "zh-Zzzz", "en-Zzzz-001"].map(t => {
		const l = new Intl.Locale(t); return l.maximize() + " " + l.minimize() }).join("|")`
	checkEval(t, likely, "en-Latn-US en|en-Latn-US en|sr-Latn-ME sr-ME|zh-Hans-CN zh|en-Latn-001 en-001")
	rt := quickjs.New(quickjs.WithNodeQuirks())
	defer rt.Close()
	if got := evalString(t, rt, likely); got != "en-Latn-US en|en-Zzzz-US en|sr-Zzzz-ME sr-ME|zh-Hans-CN zh|en-Zzzz-001 en-001" {
		t.Errorf("quirks: %s", got)
	}
}

// TestIntlNodeDivergencesV040 pins both answers to the divergences go-intl
// v0.4.0 names: the standard's, and under WithNodeQuirks Node 26.10's. Each
// formatter has to be handed the runtime's choice, and a number handed over
// as a double for ApproximateIncrement to read it as ICU does: format,
// formatToParts and toLocaleString give one answer, while a numeric string,
// never a double, and a range's ends, which ICU's range formatter reads
// accurately, are the standard's on both sides; a hexadecimal, octal or
// binary string is read exactly too, as V8 reads it. A BigInt is kept exact
// on both sides. HostAbbreviations, the host's zone where nothing names it,
// depends on the machine, and go-intl's own tests pin it.
func TestIntlNodeDivergencesV040(t *testing.T) {
	t.Parallel()
	const inc = `{minimumFractionDigits: 2, maximumFractionDigits: 2, roundingIncrement: 2}`
	for _, c := range []struct {
		name, src, standard, node string
	}{
		{"AccountingNever", `new Intl.NumberFormat("nb", {style: "currency", currency: "EUR",
			currencySign: "accounting", signDisplay: "never"}).format(-1)`, "€\u00a01,00", "1,00\u00a0€"},
		{"RelativeEpsilon", `(r => [r.format(0.0001, "day"), r.format(1.004, "day"), r.format(-1.996, "day")].join("|"))(
			new Intl.RelativeTimeFormat("en", {numeric: "auto"}))`,
			"in 0 days|in 1.004 days|1.996 days ago", "today|tomorrow|1.996 days ago"},
		{"ApproximateIncrement", `(nf => [nf.format(3.9967620239602476e27),
			nf.formatToParts(1.2345678901234567e20).map(p => p.value).join(""),
			(0.30000000000000004).toLocaleString("en", ` + inc + `)].join("|"))(new Intl.NumberFormat("en", ` + inc + `))`,
			"3,996,762,023,960,247,600,000,000,000.00|123,456,789,012,345,670,000.00|0.30",
			"3,996,762,023,960,248,000,000,000,000.00|123,456,789,012,345,660,000.00|0.30"},
		{"ApproximateIncrement, decimals", `(nf => [nf.format("3.9967620239602476e27"),
			nf.formatRange(0.30000000000000004, 3.9967620239602476e27)].join("|"))(new Intl.NumberFormat("en", ` + inc + `))`,
			"3,996,762,023,960,247,600,000,000,000.00|0.30–3,996,762,023,960,247,600,000,000,000.00",
			"3,996,762,023,960,247,600,000,000,000.00|0.30–3,996,762,023,960,247,600,000,000,000.00"},
		{"numeric strings", `(nf => [nf.format("0x1fffffffffffffffff"), nf.format("0o777"), nf.format("-0x10"),
			nf.format(""), nf.formatRange("", 5), nf.formatRange("0x10", "0x1fffffffffffffffff"),
			new Intl.NumberFormat("en", ` + inc + `).format("0x" + "f".repeat(16))].join("|"))(new Intl.NumberFormat("en"))`,
			"590,295,810,358,705,651,711|511|NaN|0|0–5|16–590,295,810,358,705,651,711|18,446,744,073,709,551,615.00",
			"590,295,810,358,705,651,711|511|NaN|0|0–5|16–590,295,810,358,705,651,711|18,446,744,073,709,551,615.00"},
		{"CurrencyFormats", `["symbol", "name"].map(d => new Intl.NumberFormat("en-DE",
			{style: "currency", currency: "USD", currencyDisplay: d}).format(-1234.5)).join("|")`,
			"-1.234,50\u00a0US$|-1.234,50 US dollars", "-US$1,234.50|-US$1,234.50 US dollars"},
		{"EmptyListItems", `[["a", "", "b"], [""]].map(l => JSON.stringify(new Intl.ListFormat("en").formatToParts(l)
			.map(p => p.type[0] + ":" + p.value))).join("|")`,
			`["e:a","l:, ","e:","l:, and ","e:b"]|["e:"]`, `["e:a","l:, , and ","e:b"]|[]`},
		{"HourCycleStyles", `new Intl.DateTimeFormat("en-US-u-hc-h23", {timeStyle: "medium", hour12: true,
			timeZone: "UTC"}).format(Date.UTC(2020, 0, 1, 14, 12, 47))`, "2:12:47 PM", "02:12:47 PM"},
		{"IdenticalPrefix", `[new Intl.Collator("ar", {numeric: true}).compare("١٥", "١٠٠"),
			new Intl.Collator("en", {numeric: true}).compare("1é", "1𝟏"),
			new Intl.Collator("en", {ignorePunctuation: true}).compare("-", "-ं")].join(" ")`, "-1 -1 0", "1 1 -1"},
		{"BigInt", `(nf => [nf.format(-(10n ** 20n) - 1n), nf.format(10n ** 400n).length,
			nf.formatRange(10n ** 400n, 10n ** 401n).length].join("|"))(new Intl.NumberFormat("en"))`,
			"-100,000,000,000,000,000,001|534|1070", "-100,000,000,000,000,000,001|534|535"},
	} {
		for _, side := range []struct {
			opts []quickjs.Option
			want string
		}{{nil, c.standard}, {[]quickjs.Option{quickjs.WithNodeQuirks()}, c.node}} {
			rt := quickjs.New(side.opts...)
			if got := evalString(t, rt, c.src); got != side.want {
				t.Errorf("%s, %d options: %q, want %q", c.name, len(side.opts), got, side.want)
			}
			rt.Close()
		}
	}
}

// TestIntlDoubleRangeIdentity pins go-intl's DoubleRangeIdentity: a range
// whose ends are the same double but not the same number is written in
// full, as ECMA-402 has it, and under WithNodeQuirks as the first end marked
// approximate, as Node writes it, ICU comparing a decimal that does not fit
// in an int64 by the double nearest it. An int64 is compared as one and
// never equals a double, and a hexadecimal string below 2^53 - 1 is a
// Number, as V8 makes it. Node v26.10's are the answers.
func TestIntlDoubleRangeIdentity(t *testing.T) {
	t.Parallel()
	const src = `(r => [
		r({maximumFractionDigits: 20}, "0.1", "0.10000000000000000001"),
		r({maximumFractionDigits: 20}, 0.1, "0.10000000000000000001"),
		r({}, 10n ** 30n, 10n ** 30n + 1n),
		r({}, -(2n ** 63n) - 1n, -(2n ** 63n) - 2n),
		r({}, 2n ** 63n - 1n, 2n ** 63n - 2n),
		r({}, 2 ** 53, 2n ** 53n + 1n),
		r({maximumFractionDigits: 20}, "0x10", "16.0000000000000000001"),
		r({style: "unit", unit: "meter", unitDisplay: "long", maximumFractionDigits: 20}, 1, "1.0000000000000000001"),
		r({}, -0, 0),
	].join("|"))((o, a, b) => new Intl.NumberFormat("en", o).formatRange(a, b))`
	for _, c := range []struct {
		opts []quickjs.Option
		want string
	}{
		{nil, "0.1–0.10000000000000000001|0.1–0.10000000000000000001|" +
			"1,000,000,000,000,000,000,000,000,000,000–1,000,000,000,000,000,000,000,000,000,001|" +
			"-9,223,372,036,854,775,809 – -9,223,372,036,854,775,810|" +
			"9,223,372,036,854,775,807–9,223,372,036,854,775,806|" +
			"9,007,199,254,740,992–9,007,199,254,740,993|16–16.0000000000000000001|1–1.0000000000000000001 meters|-0 – 0"},
		{[]quickjs.Option{quickjs.WithNodeQuirks()}, "~0.1|~0.1|" +
			"~1,000,000,000,000,000,000,000,000,000,000|~-9,223,372,036,854,775,809|" +
			"9,223,372,036,854,775,807–9,223,372,036,854,775,806|" +
			"9,007,199,254,740,992–9,007,199,254,740,993|~16|~1 meter|-0 – 0"},
	} {
		rt := quickjs.New(c.opts...)
		if got := evalString(t, rt, src); got != c.want {
			t.Errorf("%d options:\n got %q\nwant %q", len(c.opts), got, c.want)
		}
		rt.Close()
	}
}

// The divergences of Node's that go-intl adds after the ones standards mode
// was written for take the standard's side there too: resolvedOptions
// reports the year a pattern writes as the week-based year, as Telugu's
// month and year does (go-intl's WeekYearOmitted), and getTimezoneOffset
// counts a local mean time's seconds, Abidjan's 16 minutes and 8 seconds in
// 1900 (WholeMinuteOffset). WithNodeQuirks answers as Node 26 does.
func TestIntlLaterDivergences(t *testing.T) {
	t.Parallel()
	const year = `String(new Intl.DateTimeFormat("te", {calendar: "buddhist", year: "numeric", month: "long", timeZone: "UTC"}).resolvedOptions().year)`
	const offset = `String(new Date(-2208988800000).getTimezoneOffset())`
	const annotated = `(function() { try { return String(Temporal.Instant.from("2020-06-15T12:00Z[a=b]")) } catch (e) { return e.name } })()`
	const monthDay = `String(Temporal.PlainMonthDay.from({year: 1000000000000004, monthCode: "M02", day: 29}))`
	for _, c := range []struct {
		quirks                            bool
		year, offset, annotated, monthDay string
	}{
		{false, "numeric", "16.133333333333333", "2020-06-15T12:00:00Z", "02-29"},
		{true, "undefined", "16", "RangeError", "02-28"},
	} {
		var opts []quickjs.Option
		if c.quirks {
			opts = append(opts, quickjs.WithNodeQuirks())
		}
		rt := quickjs.New(opts...)
		rt.SetTimeZone(time.FixedZone("Africa/Abidjan", 0))
		if got := evalString(t, rt, year); got != c.year {
			t.Errorf("quirks %v: year %q, want %q", c.quirks, got, c.year)
		}
		if got := evalString(t, rt, offset); got != c.offset {
			t.Errorf("quirks %v: offset %q, want %q", c.quirks, got, c.offset)
		}
		if got := evalString(t, rt, annotated); got != c.annotated {
			t.Errorf("quirks %v: annotation %q, want %q", c.quirks, got, c.annotated)
		}
		if got := evalString(t, rt, monthDay); got != c.monthDay {
			t.Errorf("quirks %v: month and day %q, want %q", c.quirks, got, c.monthDay)
		}
		rt.Close()
	}
}

// The runtime's locale is ICU's default locale, as V8's is, whose data ICU
// reads where a locale's own leaves something out: ICU has no collation
// data for Akan, so the collations Intl.Locale lists for it are the
// default locale's, Korean's among them "searchjl".
func TestIntlLocaleIsTheDefault(t *testing.T) {
	t.Parallel()
	const listed = `String(new Intl.Locale("ak").getCollations().includes("searchjl"))`
	for _, c := range []struct{ locale, want string }{
		{"ko-KR", "true"},
		{"en-US", "false"},
	} {
		rt := quickjs.New(quickjs.WithLocale(c.locale))
		if got := evalString(t, rt, listed); got != c.want {
			t.Errorf("%s: %s, want %s", c.locale, got, c.want)
		}
		// Setting another locale is a default of its own.
		rt.SetLocale("ko-KR")
		if got := evalString(t, rt, listed); got != "true" {
			t.Errorf("%s, then ko-KR: %s, want true", c.locale, got)
		}
		rt.Close()
	}
}
