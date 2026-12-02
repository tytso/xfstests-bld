package main

import (
	"regexp"
	"strconv"
	"strings"
)

// SerialEventKind classifies parsed events from a test VM's serial console.
type SerialEventKind int

const (
	SerialEventStatus SerialEventKind = iota + 1
	SerialEventTestStart
	SerialEventKmsgTestStart
	SerialEventBootBanner
	SerialEventAnomaly
	SerialEventWarn
)

// AnomalyKind identifies a fatal or stall-indicating kernel message observed
// on the serial console.
type AnomalyKind string

const (
	AnomalyNone            AnomalyKind = ""
	AnomalyPanic           AnomalyKind = "panic"
	AnomalyHungTask        AnomalyKind = "hung_task"
	AnomalySoftLockup      AnomalyKind = "soft_lockup"
	AnomalyHardLockup      AnomalyKind = "hard_lockup"
	AnomalyRCUStall        AnomalyKind = "rcu_stall"
	AnomalyWorkqueueLockup AnomalyKind = "workqueue_lockup"
	AnomalyOops            AnomalyKind = "oops"
)

// SerialEvent is a single chronologically ordered event extracted from a VM's
// serial console stream.
type SerialEvent struct {
	Kind      SerialEventKind
	Config    string
	Flavor    string
	HasFlavor bool
	TestName  string
	Progress  string
	Timestamp int64
	Display   string
	Reason    string
	Anomaly   AnomalyKind
	RawLine   string
}

const (
	serialEventPrefix   = "GCE-XFSTESTS-EVENT: "
	maxPendingLineBytes = 64 * 1024
	maxRawLineLogBytes  = 256
)

var (
	ansiCSIRe      = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	printkPrefixRe = regexp.MustCompile(`^(?:\[\s*[0-9]+\.[0-9]+\]\s*(?:\[\s*[A-Za-z][0-9]+\]\s*)?)+`)
	kmsgRunTestRe  = regexp.MustCompile(`^run fstests ([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+) at ([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2})\b`)
	bootBannerRe   = regexp.MustCompile(`^Linux version \S+`)
)

type anomalyPattern struct {
	kind AnomalyKind
	re   *regexp.Regexp
}

// anomalyPatterns matches concrete kernel crash/hang/lockup signatures across
// x86_64 and arm64 Linux kernels (4.x-6.x) while deliberately excluding
// WARNING:, BUG: MAX_LOCKDEP_*, non-fatal debug checks (e.g. sleeping function
// called from invalid context), UBSAN/KCSAN, and OOM killer messages.
var anomalyPatterns = []anomalyPattern{
	{
		kind: AnomalyPanic,
		re:   regexp.MustCompile(`Kernel panic - not syncing:`),
	},
	{
		kind: AnomalyHardLockup,
		re:   regexp.MustCompile(`Watchdog detected hard LOCKUP on cpu [0-9]+`),
	},
	{
		kind: AnomalySoftLockup,
		re:   regexp.MustCompile(`(?:watchdog: )?BUG: soft lockup - CPU#[0-9]+ stuck for [0-9]+s!`),
	},
	{
		kind: AnomalyWorkqueueLockup,
		re:   regexp.MustCompile(`BUG: workqueue lockup - pool`),
	},
	{
		kind: AnomalyHungTask,
		re:   regexp.MustCompile(`INFO: task [^:]+:[0-9]+ blocked for more than [0-9]+ seconds\.`),
	},
	{
		kind: AnomalyRCUStall,
		re:   regexp.MustCompile(`INFO: rcu_(?:preempt|sched|bh) (?:self-detected stalls? on CPUs?(?:/tasks:)?|detected (?:expedited )?stalls? on CPUs/tasks:)`),
	},
	{
		kind: AnomalyOops,
		re: regexp.MustCompile(
			`kernel BUG at |` +
				`BUG: (?:kernel NULL pointer dereference|unable to handle (?:page fault|kernel (?:paging request|NULL pointer dereference)))|` +
				`Unable to handle kernel (?:paging request|NULL pointer dereference|access to user memory|execution of user memory|read from unreadable memory)|` +
				`Internal error: Oops:|` +
				`Oops: (?:[0-9a-fA-F]+ \[#|general protection fault)|` +
				`general protection fault:`,
		),
	},
}

// SerialScanner incrementally parses streaming serial port output chunks into
// chronological SerialEvents while safely handling partial lines across polls,
// CRLF, ANSI escapes, and bounded memory.
type SerialScanner struct {
	pending  []byte
	dropping bool
}

// ResetPartial discards any buffered incomplete line. Call this on serial
// buffer gaps (output.Start > offset), buffer resets, or Spot VM termination.
func (s *SerialScanner) ResetPartial() {
	s.pending = s.pending[:0]
	s.dropping = false
}

// Feed consumes a new serial console chunk and returns all events parsed from
// complete lines in chronological order.
func (s *SerialScanner) Feed(chunk string) []SerialEvent {
	if chunk == "" {
		return nil
	}
	var events []SerialEvent
	start := 0
	for i := 0; i < len(chunk); i++ {
		if chunk[i] != '\n' {
			continue
		}
		seg := chunk[start:i]
		start = i + 1
		if s.dropping {
			s.dropping = false
			s.pending = s.pending[:0]
			continue
		}
		var line string
		if len(s.pending) > 0 {
			if len(s.pending)+len(seg) > maxPendingLineBytes {
				s.pending = s.pending[:0]
				continue
			}
			s.pending = append(s.pending, seg...)
			line = string(s.pending)
			s.pending = s.pending[:0]
		} else if len(seg) <= maxPendingLineBytes {
			line = seg
		} else {
			continue
		}
		if ev, ok := parseSerialLine(line); ok {
			events = append(events, ev)
		}
	}

	if start < len(chunk) && !s.dropping {
		rem := chunk[start:]
		if len(s.pending)+len(rem) > maxPendingLineBytes {
			s.pending = s.pending[:0]
			s.dropping = true
		} else {
			s.pending = append(s.pending, rem...)
		}
	}
	return events
}

func sanitizeSerialLine(raw string) string {
	s := strings.ReplaceAll(raw, "\r", "")
	if strings.ContainsRune(s, '\x1b') {
		s = ansiCSIRe.ReplaceAllString(s, "")
	}
	return strings.TrimSpace(s)
}

func truncateForLog(s string) string {
	if len(s) <= maxRawLineLogBytes {
		return s
	}
	return s[:maxRawLineLogBytes] + "..."
}

// normalizeKernelFlavor canonicalizes a flavor string into "", "kasan",
// "lockdep", or "kasan+lockdep". Unrecognized tokens are ignored.
func normalizeKernelFlavor(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "-" {
		return ""
	}
	hasKasan := false
	hasLockdep := false
	for _, part := range strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool {
		return r == '+' || r == ',' || r == '-'
	}) {
		switch part {
		case "kasan":
			hasKasan = true
		case "lockdep":
			hasLockdep = true
		}
	}
	switch {
	case hasKasan && hasLockdep:
		return "kasan+lockdep"
	case hasKasan:
		return "kasan"
	case hasLockdep:
		return "lockdep"
	default:
		return ""
	}
}

func parseStructuredEvent(afterPrefix string, rawLine string) (SerialEvent, bool) {
	metaPart, displayPart, hasSep := strings.Cut(afterPrefix, " | ")
	if !hasSep {
		metaPart, displayPart, hasSep = strings.Cut(afterPrefix, "|")
	}
	fields := strings.Fields(metaPart)
	if len(fields) < 2 || fields[0] != "v1" {
		return SerialEvent{}, false
	}

	var kind, cfg, flavor, testName, progress, reason string
	var hasFlavor bool
	var ts int64
	for _, tok := range fields[1:] {
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		switch k {
		case "kind":
			kind = v
		case "ts":
			if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
				ts = parsed
			}
		case "cfg":
			if v != "-" {
				cfg = v
			}
		case "flavor":
			hasFlavor = true
			flavor = normalizeKernelFlavor(v)
		case "test":
			if v != "-" {
				testName = v
			}
		case "progress":
			if v != "-" {
				progress = v
			}
		case "reason":
			if v != "-" {
				reason = v
			}
		}
	}

	display := strings.TrimSpace(displayPart)
	ev := SerialEvent{
		Config:    cfg,
		Flavor:    flavor,
		HasFlavor: hasFlavor,
		TestName:  testName,
		Progress:  progress,
		Timestamp: ts,
		Display:   display,
		Reason:    reason,
		RawLine:   truncateForLog(rawLine),
	}

	switch kind {
	case "test":
		if testName == "" {
			return SerialEvent{}, false
		}
		ev.Kind = SerialEventTestStart
		return ev, true
	case "status":
		if display == "" {
			return SerialEvent{}, false
		}
		ev.Kind = SerialEventStatus
		return ev, true
	case "warn":
		if display == "" {
			return SerialEvent{}, false
		}
		ev.Kind = SerialEventWarn
		return ev, true
	default:
		return SerialEvent{}, false
	}
}

func parseSerialLine(raw string) (SerialEvent, bool) {
	line := sanitizeSerialLine(raw)
	if line == "" {
		return SerialEvent{}, false
	}

	// Structured gce-logger events take precedence and are never matched
	// against kernel anomaly patterns.
	if idx := strings.Index(line, serialEventPrefix); idx >= 0 {
		return parseStructuredEvent(line[idx+len(serialEventPrefix):], line)
	}

	// Strip optional kernel printk timestamp/caller prefixes before matching.
	body := strings.TrimSpace(printkPrefixRe.ReplaceAllString(line, ""))
	if body == "" {
		return SerialEvent{}, false
	}

	for _, pat := range anomalyPatterns {
		if pat.re.MatchString(body) {
			return SerialEvent{
				Kind:    SerialEventAnomaly,
				Anomaly: pat.kind,
				RawLine: truncateForLog(body),
			}, true
		}
	}

	if m := kmsgRunTestRe.FindStringSubmatch(body); len(m) == 3 {
		return SerialEvent{
			Kind:     SerialEventKmsgTestStart,
			TestName: m[1],
			Display:  m[2],
			RawLine:  truncateForLog(body),
		}, true
	}

	if bootBannerRe.MatchString(body) {
		return SerialEvent{
			Kind:    SerialEventBootBanner,
			RawLine: truncateForLog(body),
		}, true
	}

	return SerialEvent{}, false
}
