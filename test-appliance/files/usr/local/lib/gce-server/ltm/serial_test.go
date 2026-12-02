package main

import (
	"strings"
	"testing"
)

func TestSerialScannerStructuredEventsAndChunking(t *testing.T) {
	var sc SerialScanner

	// Split a single event across three chunks with CRLF and ANSI escapes.
	c1 := "\x1b[0;32mGCE-XFSTESTS-EVENT: v1 kind=test ts=1764398400 "
	c2 := "cfg=ext4/4k flavor=kasan+lockdep test=generic/475 progress=42% future=ignored"
	c3 := " | 14:22 ext4/4k 42% generic/475\x1b[0m\r\n" +
		"GCE-XFSTESTS-EVENT: v1 kind=status ts=1764398500 cfg=ext4/4k flavor=- | 14:23 ext4/4k post-test cleanup\n"

	if evs := sc.Feed(c1); len(evs) != 0 {
		t.Fatalf("expected 0 events on partial line 1, got %+v", evs)
	}
	if evs := sc.Feed(c2); len(evs) != 0 {
		t.Fatalf("expected 0 events on partial line 2, got %+v", evs)
	}
	evs := sc.Feed(c3)
	if len(evs) != 2 {
		t.Fatalf("expected 2 events, got %d: %+v", len(evs), evs)
	}

	e0 := evs[0]
	if e0.Kind != SerialEventTestStart || e0.Config != "ext4/4k" ||
		e0.Flavor != "kasan+lockdep" || !e0.HasFlavor ||
		e0.TestName != "generic/475" || e0.Progress != "42%" ||
		e0.Timestamp != 1764398400 || e0.Display != "14:22 ext4/4k 42% generic/475" {
		t.Fatalf("unexpected test start event: %+v", e0)
	}

	e1 := evs[1]
	if e1.Kind != SerialEventStatus || e1.Config != "ext4/4k" ||
		e1.Flavor != "" || !e1.HasFlavor ||
		e1.Display != "14:23 ext4/4k post-test cleanup" {
		t.Fatalf("unexpected status event: %+v", e1)
	}
}

func TestSerialScannerInterleavedAndResetPartialAndOversizedLine(t *testing.T) {
	var sc SerialScanner

	// Interleaved prefix before structured event still parses, and status
	// containing "Oops:" does NOT trigger a kernel anomaly.
	evs := sc.Feed("[  12.345678] partial-msg GCE-XFSTESTS-EVENT: v1 kind=status ts=100 cfg=- flavor=- | 14:00 Oops: benign text\n")
	if len(evs) != 1 || evs[0].Kind != SerialEventStatus {
		t.Fatalf("expected single status event, got %+v", evs)
	}

	// Partial line dropped on ResetPartial (simulating serial gap).
	sc.Feed("Kernel panic - not ")
	sc.ResetPartial()
	if evs := sc.Feed("syncing: leftover\n"); len(evs) != 0 {
		t.Fatalf("expected no event after ResetPartial, got %+v", evs)
	}

	// Oversized unterminated line > 64 KiB must be dropped without matching tail.
	big := strings.Repeat("x", maxPendingLineBytes+1024)
	if evs := sc.Feed(big); len(evs) != 0 {
		t.Fatalf("expected 0 events on oversized partial line, got %+v", evs)
	}
	if evs := sc.Feed("Kernel panic - not syncing: tail-of-huge-line\n"); len(evs) != 0 {
		t.Fatalf("expected dropped tail of oversized line, got %+v", evs)
	}
	// Scanner recovers cleanly on the next normal line.
	evs = sc.Feed("Kernel panic - not syncing: real panic\n")
	if len(evs) != 1 || evs[0].Kind != SerialEventAnomaly || evs[0].Anomaly != AnomalyPanic {
		t.Fatalf("expected scanner recovery after oversized line, got %+v", evs)
	}
}

func TestSerialScannerKernelAnomaliesAndExclusions(t *testing.T) {
	positives := []struct {
		line string
		want AnomalyKind
	}{
		{"[  123.456789] Kernel panic - not syncing: Fatal exception", AnomalyPanic},
		{"[  123.456789][ T1234] Kernel panic - not syncing: VFS: Unable to mount root fs", AnomalyPanic},
		{"[  245.100000] INFO: task fsstress:4321 blocked for more than 120 seconds.", AnomalyHungTask},
		{"[  300.000000] watchdog: BUG: soft lockup - CPU#1 stuck for 26s! [kworker/1:0:42]", AnomalySoftLockup},
		{"[  300.000000] BUG: soft lockup - CPU#0 stuck for 22s! [dd:99]", AnomalySoftLockup},
		{"[  400.000000] NMI watchdog: Watchdog detected hard LOCKUP on cpu 0", AnomalyHardLockup},
		{"[  400.000000] Watchdog detected hard LOCKUP on cpu 3", AnomalyHardLockup},
		{"[  500.000000] rcu: INFO: rcu_preempt self-detected stall on CPU", AnomalyRCUStall},
		{"[  500.000000] rcu: INFO: rcu_preempt detected stalls on CPUs/tasks:", AnomalyRCUStall},
		{"[  500.000000] rcu: INFO: rcu_sched self-detected stall on CPUs/tasks:", AnomalyRCUStall},
		{"[  500.000000] INFO: rcu_sched detected expedited stalls on CPUs/tasks:", AnomalyRCUStall},
		{"[  600.000000] BUG: workqueue lockup - pool cpus=0 node=0 flags=0x0 nice=0 stuck for 35s!", AnomalyWorkqueueLockup},
		{"[  700.000000] BUG: kernel NULL pointer dereference, address: 0000000000000018", AnomalyOops},
		{"[  700.000000] BUG: unable to handle page fault for address: ffff888100000000", AnomalyOops},
		{"[  700.000000] BUG: unable to handle kernel paging request at ffff888100000000", AnomalyOops},
		{"[  700.000000] Unable to handle kernel NULL pointer dereference at virtual address 0000000000000000", AnomalyOops},
		{"[  700.000000] Internal error: Oops: 0000000096000004 [#1] PREEMPT SMP", AnomalyOops},
		{"[  700.000000] Oops: 0000 [#1] PREEMPT SMP NOPTI", AnomalyOops},
		{"[  700.000000] Oops: general protection fault, probably for non-canonical address 0xdffffc0000000000: 0000 [#1] SMP KASAN", AnomalyOops},
		{"[  700.000000] general protection fault: 0000 [#1] SMP", AnomalyOops},
		{"[  700.000000] kernel BUG at fs/ext4/extents.c:1234!", AnomalyOops},
	}

	for _, tc := range positives {
		var sc SerialScanner
		evs := sc.Feed(tc.line + "\n")
		if tc.want == AnomalyNone {
			if len(evs) != 0 {
				t.Errorf("line %q: expected no event, got %+v", tc.line, evs)
			}
			continue
		}
		if len(evs) != 1 || evs[0].Kind != SerialEventAnomaly || evs[0].Anomaly != tc.want {
			t.Errorf("line %q: got %+v, want anomaly %q", tc.line, evs, tc.want)
		}
	}

	// Explicitly excluded non-fatal/deliberate lines must produce zero events.
	negatives := []string{
		"[   10.000000] WARNING: CPU: 0 PID: 123 at fs/xfs/xfs_inode.c:456",
		"[   11.000000] BUG: MAX_LOCKDEP_CHAIN_HLOCKS too low!",
		"[   12.000000] BUG: MAX_STACK_TRACE_ENTRIES too low!",
		"[   13.000000] BUG: sleeping function called from invalid context at mm/slab.h:123",
		"[   14.000000] BUG: scheduling while atomic: fsstress/456/0x00000002",
		"[   15.000000] BUG: using smp_processor_id() in preemptible [00000000] code",
		"[   16.000000] UBSAN: shift-out-of-bounds in fs/ext4/super.c:100",
		"[   17.000000] BUG: KCSAN: data-race in ext4_mark_iloc_dirty",
		"[   18.000000] Out of memory: Killed process 9999 (fsx) total-vm:1024kB",
		"[   19.000000] EXT4-fs error (device dm-0): ext4_lookup:1825: inode #2: comm ls: deleted inode referenced",
		"[    0.500000] ACPI Error: AE_NOT_FOUND, While resolving a named reference package element",
	}
	var sc SerialScanner
	for _, line := range negatives {
		if evs := sc.Feed(line + "\n"); len(evs) != 0 {
			t.Errorf("expected negative line %q to be ignored, got %+v", line, evs)
		}
	}
}

func TestSerialScannerFallbackKmsgAndBootBannerAndChronology(t *testing.T) {
	var sc SerialScanner
	chunk := strings.Join([]string{
		"[    0.000000] Linux version 6.18.0-xfstests-kasan (gcc 14.2.0) #1 SMP PREEMPT_DYNAMIC",
		"[   42.123456] run fstests generic/001 at 2026-11-29 14:22:01",
		"[   50.000000] BUG: kernel NULL pointer dereference, address: 0000000000000008",
		"[   55.000000] run fstests generic/002 at 2026-11-29 14:22:14",
		"",
	}, "\n")
	evs := sc.Feed(chunk)
	if len(evs) != 4 {
		t.Fatalf("expected 4 chronological events, got %d: %+v", len(evs), evs)
	}
	if evs[0].Kind != SerialEventBootBanner {
		t.Errorf("event 0: want boot banner, got %+v", evs[0])
	}
	if evs[1].Kind != SerialEventKmsgTestStart || evs[1].TestName != "generic/001" {
		t.Errorf("event 1: want kmsg generic/001, got %+v", evs[1])
	}
	if evs[2].Kind != SerialEventAnomaly || evs[2].Anomaly != AnomalyOops {
		t.Errorf("event 2: want oops, got %+v", evs[2])
	}
	if evs[3].Kind != SerialEventKmsgTestStart || evs[3].TestName != "generic/002" {
		t.Errorf("event 3: want kmsg generic/002, got %+v", evs[3])
	}
}

func TestSerialScannerWarnEvents(t *testing.T) {
	var sc SerialScanner
	chunk := strings.Join([]string{
		"GCE-XFSTESTS-EVENT: v1 kind=warn ts=1764398600 cfg=xfs/v4 flavor=lockdep test=xfs/525 reason=test_dir_enospc | 14:24 xfs/v4 TEST_DIR enospc (avail=0KiB used=8192000KiB total=8192000KiB before xfs/525)",
		"GCE-XFSTESTS-EVENT: v1 kind=warn ts=1764398601 cfg=xfs/v4 flavor=- test=xfs/526 reason=test_dir_eio |   ",
		"GCE-XFSTESTS-EVENT: v1 kind=warn ts=1764398602 cfg=ext4/4k flavor=- test=generic/001 reason=test_dir_error | 14:25 Oops: harmless warn text",
		"",
	}, "\n")
	evs := sc.Feed(chunk)
	if len(evs) != 2 {
		t.Fatalf("expected 2 warn events (empty display dropped), got %d: %+v", len(evs), evs)
	}
	e0 := evs[0]
	if e0.Kind != SerialEventWarn || e0.Config != "xfs/v4" || e0.Flavor != "lockdep" ||
		e0.TestName != "xfs/525" || e0.Reason != "test_dir_enospc" ||
		!strings.Contains(e0.Display, "TEST_DIR enospc") {
		t.Fatalf("unexpected warn event 0: %+v", e0)
	}
	e1 := evs[1]
	if e1.Kind != SerialEventWarn || e1.Reason != "test_dir_error" {
		t.Fatalf("expected structured warn (not kernel oops) for event 1, got %+v", e1)
	}
}
