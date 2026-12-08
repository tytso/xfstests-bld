#!/bin/bash

API_MAJOR=1
API_MINOR=5
if test -f "${GCE_FUNCS:-/usr/local/lib/gce-funcs}" ; then
    . "${GCE_FUNCS:-/usr/local/lib/gce-funcs}"
fi
. "${TEST_CONFIG:-/root/test-config}"
. "${RUNTESTS_UTILS:-/root/runtests_utils}"

runtests_setup "$@"

if test -n "$FSTESTOPT" ; then
	set $FSTESTOPT
else
	set ""
fi

RPT_COUNT=1
FAIL_LOOP_COUNT=4
NO_TRUNCATE=
NEW_COUNT=

while [ "$1" != "" ]; do
  case $1 in
    aex)
	DO_AEX=t
	;;
    count) shift
	RPT_COUNT=$1
	FAIL_LOOP_COUNT=0
	;;
    new_count)
	NEW_COUNT=t
	;;
    fail_loop_count) shift
	FAIL_LOOP_COUNT=$1
	;;
    no_punch)
	ALL_FSSTRESS_AVOID="$ALL_FSSTRESS_AVOID -f punch=0"
	ALL_FSX_AVOID="$ALL_FSX_AVOID -H"
	ALL_XFS_IO_AVOID="$ALL_XFS_IO_AVOID fpunch"
	FSTESTSET="$FSTESTSET -x punch"
	;;
    no_collapse)
	ALL_FSSTRESS_AVOID="$ALL_FSSTRESS_AVOID -f collapse=0"
	ALL_FSX_AVOID="$ALL_FSX_AVOID -C"
	ALL_XFS_IO_AVOID="$ALL_XFS_IO_AVOID fcollapse"
	FSTESTSET="$FSTESTSET -x collapse"
	;;
    no_insert)
	ALL_FSSTRESS_AVOID="$ALL_FSSTRESS_AVOID -f insert=0"
	ALL_FSX_AVOID="$ALL_FSX_AVOID -I"
	ALL_XFS_IO_AVOID="$ALL_XFS_IO_AVOID finsert"
	FSTESTSET="$FSTESTSET -x insert"
	;;
    no_zero)
	ALL_FSSTRESS_AVOID="$ALL_FSSTRESS_AVOID -f zero=0"
	ALL_FSX_AVOID="$ALL_FSX_AVOID -z"
	ALL_XFS_IO_AVOID="$ALL_XFS_IO_AVOID zero"
	FSTESTSET="$FSTESTSET -x zero"
	;;
    extra_opt) shift
	EXTRA_OPT="$EXTRA_OPT $1"
	;;
    soak) shift
	export SOAK_DURATION="$1"
	;;
    no_truncate_test_files)
	NO_TRUNCATE=t
	;;
    mkfs_config) shift
	MKFS_CONFIG="$1"
	;;
    *)
	echo " "
	echo "Unrecognized option $1"
	echo " "
  esac
  shift
done

gen_version_files
MKFS_CONFIG_GLOBAL_ERR=
if test -n "$MKFS_CONFIG" -a "$MKFS_CONFIG" != "none" ; then
    mkfs_cfg_found=
    for i in "$FS_CFG_ROOT"/*/mkfs_cfg/"$MKFS_CONFIG.conf" \
	     "$XFSTESTS_DIR/share/xfsprogs/mkfs/$MKFS_CONFIG.conf" ; do
	if test -f "$i" ; then
	    mkfs_cfg_found=yes
	    break
	fi
    done
    if test -z "$mkfs_cfg_found" ; then
	MKFS_CONFIG_GLOBAL_ERR="mkfs_config $MKFS_CONFIG does not exist"
	echo " "
	echo "$MKFS_CONFIG_GLOBAL_ERR!"
	echo " "
    fi
fi
umount "$PRI_TST_DEV" >& /dev/null
umount "$SM_TST_DEV" >& /dev/null
PRIMARY_FS_ERR=
PRI_TST_DEV_ERR=
if ! get_fs_config "$FSTESTTYP" "$FS_CFG_ROOT" ; then
    PRIMARY_FS_ERR="Unsupported primary file system type $FSTESTTYP"
    echo "$PRIMARY_FS_ERR"
fi

PRI_TST_SKIP_MKFS_CFG="$MKFS_CONFIG_FILE"
if test -z "$PRIMARY_FS_ERR" -a -z "$MKFS_CONFIG_GLOBAL_ERR" -a \
	"$FSTESTTYP" = "xfs" -a "$MKFS_CONFIG" != "none" -a \
	-z "$PRI_TST_SKIP_MKFS_CFG" ; then
    if xfs_select_auto_mkfs_config "$FS_CFG_ROOT" ; then
	PRI_TST_SKIP_MKFS_CFG="$XFS_AUTO_MKFS_CONFIG_FILE"
    else
	PRI_TST_SKIP_MKFS_CFG="error"
    fi
fi

if test -z "$PRIMARY_FS_ERR" -a -z "$MKFS_CONFIG_GLOBAL_ERR" -a \
	-b "$PRI_TST_DEV" -a -z "$PRI_TST_SKIP_MKFS_CFG" ; then
    if test "$(blkid -s TYPE -o value ""$PRI_TST_DEV"")" != "$FSTESTTYP"; then
	format_filesystem "$PRI_TST_DEV" "$DEFAULT_MKFS_OPTIONS"
	ret="$?"
	if test "$ret" -gt 0 ; then
	    PRI_TST_DEV_ERR="Failed to format primary test device $PRI_TST_DEV (exit status $ret)"
	    echo "$PRI_TST_DEV_ERR"
	fi
    fi
    if test -z "$PRI_TST_DEV_ERR" ; then
	check_filesystem "$PRI_TST_DEV" >& "/tmp/fsck.$$"
	FSCKCODE=$?
	if test $FSCKCODE -gt 1
	then
	    cat /tmp/fsck.$$
	fi

	if test $FSCKCODE -ge 8
	then
	    format_filesystem "$PRI_TST_DEV" "$DEFAULT_MKFS_OPTIONS"
	    ret="$?"
	    if test "$ret" -gt 0 ; then
		PRI_TST_DEV_ERR="Failed to format primary test device $PRI_TST_DEV (exit status $ret)"
		echo "$PRI_TST_DEV_ERR"
	    fi
	fi
    fi
fi
if test ! -f /.dockerenv -a -w /dev/kmsg ; then
    dmesg -n 5
fi
cd "$XFSTESTS_DIR"

if test -n "$FSTESTEXC" ; then
	printf '%s\n' "$FSTESTEXC" | tr ', \t' '\n\n\n' | sed '/^$/d' > /tmp/exclude-tests
else
	rm -f /tmp/exclude-tests
fi

if test -n "$RUN_ON_GCE" -a -f "${GCE_LOCAL_CONFIG:-/usr/local/lib/gce-local.config}"
then
    cp "${GCE_LOCAL_CONFIG:-/usr/local/lib/gce-local.config}" "$XFSTESTS_DIR/local.config"
fi

touch "$RESULTS/fstest-completed"
rm -f "$RUN_DIR/last_logged"

./check --help > /tmp/check-help
report_fmt=xunit
if grep -q xunit-quiet /tmp/check-help ; then
    report_fmt=xunit-quiet
fi
fail_test_loop=
if test $RPT_COUNT -eq 1 && test $FAIL_LOOP_COUNT -gt 0 && \
	grep -q -- "-L <n>" /tmp/check-help ; then
    fail_test_loop="-L $FAIL_LOOP_COUNT"
fi
check_loop_flag=
if test $RPT_COUNT -gt 1 && test -n "$NEW_COUNT" ; then
    if grep -q -- --loop= ./check ; then
	check_loop_flag="--loop=$RPT_COUNT"
    else
	check_loop_flag="-i $RPT_COUNT"
    fi
    RPT_COUNT=1
fi

runtests_before_tests

if test -n "$PRIMARY_FS_ERR" ; then
    FS="$FSTESTTYP"
    TC="setup"
    FS_PREFIX=
    RESULT_BASE=
    record_config_error "$PRIMARY_FS_ERR" "$FSTESTTYP/setup"
    FSTESTCFG=
fi

while test -n "$FSTESTCFG"
do
	clear_pool_devs
	RESULT_BASE=
	get_one_fs_config "$FS_CFG_ROOT"
	cfg_rc=$?
	if test "$cfg_rc" -eq 3 ; then
	    continue
	elif test "$cfg_rc" -ne 0 ; then
	    record_config_error "${CONFIG_ERR_REASON:-Failed to load config}" "$FS_PREFIX$FS/$TC"
	    continue
	fi
	mkdir -p "$RUN_DIR"
	echo "$FS_PREFIX$FS/$TC" > "$RUN_DIR/fstest-config"
	if test -n "$RUN_ONCE" && \
		grep -Fxq "$FS_PREFIX$FS/$TC" "$RESULTS/fstest-completed"
	then
	    echo "$FS_PREFIX$FS/$TC: already run"
	    "$GCE_LOGGER" already run
	    continue
	fi
	test -n "$RUN_ON_GCE" && "$GCE_LOGGER" "setup config"
	export RESULT_BASE="$RESULTS/${FS_PREFIX//:/-}$FS/results-$TC"
	echo "$RESULT_BASE" > "$RUN_DIR/result-base"
	if test -z "$RUN_ON_GCE" -a -n "$USE_FILESTORE" ; then
	    echo -n "BEGIN TEST $TC: $TESTNAME " ; date
	    logger "BEGIN TEST $TC: $TESTNAME "
	    echo "END TEST: $FS/$TC only supported on gce-xfstests"
	    logger "END TEST: $FS/$TC only supported on gce-xfstests"
	    record_config_error "$FS/$TC only supported on gce-xfstests"
	    continue
	fi
	if test -z "$TEST_DEV" ; then
	    if test -z "$SIZE" ; then
		echo "No TEST_DEV and no SIZE"
		record_config_error "No TEST_DEV and no SIZE"
		continue
	    fi
	    if test "$SIZE" = "large" ; then
		export TEST_DEV=$LG_TST_DEV
		export TEST_DIR=$LG_TST_MNT
	    else
		if test "$FSTESTTYP" = "$FS" -a \
			-z "$MKFS_CONFIG_FILE" -a \
			-b "$PRI_TST_DEV" -a \
			"$DEFAULT_MKFS_OPTIONS" = "$(get_mkfs_opts)"
		then
		    export TEST_DEV=$PRI_TST_DEV
		    export TEST_DIR=$PRI_TST_MNT
		else
		    export TEST_DEV=$SM_TST_DEV
		    export TEST_DIR=$SM_TST_MNT
		fi
	    fi
	fi
	if test "$TEST_DEV" = "$PRI_TST_DEV" -a -n "$PRI_TST_DEV_ERR" ; then
	    record_config_error "$PRI_TST_DEV_ERR"
	    continue
	fi
	if test -z "$SCRATCH_DEV" ; then
	    if test "$SIZE" = "large" ; then
		export SCRATCH_DEV=$LG_SCR_DEV
		export SCRATCH_MNT=$LG_SCR_MNT
		export LOGWRITES_DEV=$SM_SCR_DEV
	    else
		export SCRATCH_DEV=$SM_SCR_DEV
		export SCRATCH_MNT=$SM_SCR_MNT
		export LOGWRITES_DEV=$LG_SCR_DEV
	    fi
	fi

	if test "$SCRATCH_LOGDEV" = "/dev/XXX" ; then
		if [ -z "$TINY_SCR_DEV" ]; then
			echo "Error: No TINY_SCR_DEV set, skipping config $FS/$TC"
			record_config_error "No TINY_SCR_DEV set for SCRATCH_LOGDEV"
			continue
		fi

		export SCRATCH_LOGDEV="$TINY_SCR_DEV"
		export USE_EXTERNAL=yes
	fi

	if test "$TEST_LOGDEV" = "/dev/XXX" ; then
		if [ -z "$TINY_TST_DEV" ]; then
			echo "Error: No TINY_TST_DEV set, skipping config $FS/$TC"
			record_config_error "No TINY_TST_DEV set for TEST_LOGDEV"
			continue
		fi

		export TEST_LOGDEV="$TINY_TST_DEV"
		export USE_EXTERNAL=yes
	fi

	if test "$SCRATCH_RTDEV" = "/dev/XXX" ; then
	    export USE_EXTERNAL=yes
	    if is_dev_free "$SM_SCR_DEV" ; then
		export SCRATCH_RTDEV="$SM_SCR_DEV"
	    elif is_dev_free "$LG_SCR_DEV" ; then
		export SCRATCH_RTDEV="$LG_SCR_DEV"
	    elif is_dev_free "$SM_TST_DEV" ; then
		export SCRATCH_RTDEV="$SM_TST_DEV"
	    elif is_dev_free "$LG_TST_DEV"; then
		export SCRATCH_RTDEV="$LG_TST_DEV"
	    elif is_dev_free "$PRI_TST_DEV" ; then
		export SCRATCH_RTDEV="$PRI_TST_DEV"
	    else
		echo "WARNING: no available disk for SCRATCH_RTDEV"
		record_config_error "No available disk for SCRATCH_RTDEV"
		continue
	    fi
	fi

	if test "$TEST_RTDEV" = "/dev/XXX" ; then
	    export USE_EXTERNAL=yes
	    if is_dev_free "$SM_SCR_DEV" ; then
		export TEST_RTDEV="$SM_SCR_DEV"
	    elif is_dev_free "$LG_SCR_DEV" ; then
		export TEST_RTDEV="$LG_SCR_DEV"
	    elif is_dev_free "$SM_TST_DEV" ; then
		export TEST_RTDEV="$SM_TST_DEV"
	    elif is_dev_free "$LG_TST_DEV"; then
		export TEST_RTDEV="$LG_TST_DEV"
	    elif is_dev_free "$PRI_TST_DEV" ; then
		export TEST_RTDEV="$PRI_TST_DEV"
	    else
		echo "WARNING: no available disk for TEST_RTDEV"
		record_config_error "No available disk for TEST_RTDEV"
		continue
	    fi
	fi

	# This is required in case of BTRFS uses SCRATCH_DEV_POOL
	if [[ -n $SCRATCH_DEV_POOL ]]; then
	    lopt="--sizelimit 5GiB -L -f --show"
	    POOL0_DEV=$(losetup $lopt -o  0GiB "$LG_SCR_DEV")
	    POOL1_DEV=$(losetup $lopt -o  5GiB "$LG_SCR_DEV")
	    POOL2_DEV=$(losetup $lopt -o 10GiB "$LG_SCR_DEV")
	    POOL3_DEV=$(losetup $lopt -o 15GiB "$LG_SCR_DEV")
	    if test -z "$POOL0_DEV" -o -z "$POOL1_DEV" -o -z "$POOL2_DEV" -o -z "$POOL3_DEV" ; then
		clear_pool_devs
		record_config_error "Failed to set up loop devices for SCRATCH_DEV_POOL"
		continue
	    fi
	    SCRATCH_DEV_POOL="$SCRATCH_DEV $POOL0_DEV $POOL1_DEV $POOL2_DEV $POOL3_DEV"
	    unset SCRATCH_DEV
	fi

	case "$TEST_DEV" in
	    */ovl|9p*|virtiofs-*) ;;
	    *:/*) ;;
	    *)
		if ! [ -b "$TEST_DEV" -o -c "$TEST_DEV" ]; then
		    echo "Test device $TEST_DEV does not exist, skipping $TC config"
		    clear_pool_devs
		    record_config_error "Test device $TEST_DEV does not exist"
		    continue
		fi
		if test -z "$SCRATCH_DEV_POOL" && ! [ -b "$SCRATCH_DEV" -o -c "$SCRATCH_DEV" ]; then
		    echo "Scratch device $SCRATCH_DEV does not exist, skipping $TC config"
		    clear_pool_devs
		    record_config_error "Scratch device $SCRATCH_DEV does not exist"
		    continue
		fi
		;;
	esac
	if test -n "$ALL_FSX_AVOID"
	then
	    FSX_AVOID="$ALL_FSX_AVOID $FSX_AVOID"
	    FSX_AVOID="${FSX_AVOID/# /}"
	fi
	if test -n "$ALL_FSSTRESS_AVOID"
	then
	    FSSTRESS_AVOID="$ALL_FSSTRESS_AVOID $FSTRESS_AVOID"
	    FSSTRESS_AVOID="${FSSTRESS_AVOID/# /}"
	fi
	if test -n "$ALL_XFS_IO_AVOID"
	then
	    XFS_IO_AVOID="$ALL_XFS_IO_AVOID $XFS_IO_AVOID"
	    XFS_IO_AVOID="${XFS_IO_AVOID/# /}"
	fi
	setup_mount_opts
	gen_version_files
	if test ! -d "$RESULT_BASE" -a -d "$RESULTS/results-$TC" ; then
	    mkdir -p "$RESULTS/$FS"
	    mv "$RESULTS/results-$TC" "$RESULT_BASE"
	fi
	mkdir -p "$RESULT_BASE"
	copy_xunit_results
	echo FS: $FS_PREFIX$FS > "$RESULT_BASE/config"
	echo TESTNAME: $TESTNAME >> "$RESULT_BASE/config"
	echo TEST_DEV: $TEST_DEV >> "$RESULT_BASE/config"
	echo TEST_DIR: $TEST_DIR >> "$RESULT_BASE/config"
	echo SCRATCH_DEV: $SCRATCH_DEV >> "$RESULT_BASE/config"
	echo SCRATCH_DEV_POOL: $SCRATCH_DEV_POOL >> "$RESULT_BASE/config"
	echo SCRATCH_MNT: $SCRATCH_MNT >> "$RESULT_BASE/config"
	echo SCRATCH_LOGDEV: $SCRATCH_LOGDEV >> "$RESULT_BASE/config"
	echo TEST_LOGDEV: $TEST_LOGDEV >> "$RESULT_BASE/config"
	echo SCRATCH_RTDEV: $SCRATCH_RTDEV >> "$RESULT_BASE/config"
	echo TEST_RTDEV: $TEST_RTDEV >> "$RESULT_BASE/config"
	if test -n "$MKFS_CONFIG_FILE" ; then
	   echo MKFS_CONFIG: "${MKFS_CONFIG_NAME:-$MKFS_CONFIG}" >> "$RESULT_BASE/config"
	elif test "$MKFS_CONFIG" = "none" ; then
	   echo MKFS_CONFIG: none >> "$RESULT_BASE/config"
	fi
	if test -n "$XFS_MKFS_DEFAULTS_FILE" -a -f "$XFS_MKFS_DEFAULTS_FILE" ; then
	   cp "$XFS_MKFS_DEFAULTS_FILE" "$RESULT_BASE/mkfs-defaults.conf"
	fi
	show_mkfs_opts >> "$RESULT_BASE/config"
	show_mount_opts >> "$RESULT_BASE/config"
	if test -n "$SCRATCH_DEV_POOL" ; then
	    losetup --list -a > "$RESULT_BASE/loop-devices"
	fi
	if test "$TEST_DEV" != "$PRI_TST_DEV" ; then
	    format_filesystem "$TEST_DEV" "$(get_mkfs_opts)"
	    ret="$?"
	    if test "$ret" -gt 0 ; then
		echo "Failed to format file system: exit status $ret"
		clear_pool_devs
		record_config_error "Failed to format $TEST_DEV (exit status $ret)"
		continue
	    fi
	fi
	if test ! -f /.dockerenv -a -w /proc/sys/vm/drop_caches ; then
	    echo 3 > /proc/sys/vm/drop_caches
	fi
	[ -r /proc/slabinfo ] && cp /proc/slabinfo "$RESULT_BASE/slabinfo.before"
	[ -r /proc/meminfo ] && cp /proc/meminfo "$RESULT_BASE/meminfo.before"
	if test -n "$REQUIRE_FEATURE" -a \
		! -f "$SYSFS_ROOT/fs/$FS/features/$REQUIRE_FEATURE" ; then
	    echo -n "BEGIN TEST $TC: $TESTNAME " ; date
	    logger "BEGIN TEST $TC: $TESTNAME "
	    echo "END TEST: Kernel does not support $REQUIRE_FEATURE"
	    logger "END TEST: Kernel does not support $REQUIRE_FEATURE"
	    clear_pool_devs
	    record_config_skip "Kernel does not support $REQUIRE_FEATURE"
	    continue
	fi
	if test -n "$FSX_AVOID"
	then
	    echo FSX_AVOID: $FSX_AVOID
	    echo FSX_AVOID: $FSX_AVOID >> "$RESULT_BASE/config"
	    export FSX_AVOID
	fi
	if test -n "$FSSTRESS_AVOID"
	then
	    echo FSSTRESS_AVOID: $FSSTRESS_AVOID
	    echo FSSTRESS_AVOID: $FSSTRESS_AVOID >> "$RESULT_BASE/config"
	    export FSSTRESS_AVOID
	fi
	if test -n "$XFS_IO_AVOID"
	then
	    echo XFS_IO_AVOID: $XFS_IO_AVOID
	    echo XFS_IO_AVOID: $XFS_IO_AVOID >> "$RESULT_BASE/config"
	    export XFS_IO_AVOID
	fi
	if test -n "$TEST_SET_EXCLUDE"
	then
	    echo TEST_SET_EXCLUDE: $TEST_SET_EXCLUDE
	    echo TEST_SET_EXCLUDE: $XFS_IO_AVOID >> "$RESULT_BASE/config"
	fi
	export FSTYP=$FS
	AEX=""
	if test -n "$DO_AEX" ; then
	    files=()
	    for i in "$FS_CFG_ROOT/global_exclude" \
			"$FS_CFG_ROOT/$FS/exclude" \
			"$FS_CFG_ROOT/$BASE_FSTYPE/exclude" \
			"$FS_CFG_ROOT/$FS/cfg/$TC.exclude" \
			"$FS_CFG_ROOT/exclude.$XFSTESTS_FLAVOR" ; do
		test -f "$i" && files+=("$i")
	    done
	    if [ ${#files[@]} -gt 0 ]; then
		sed -e 's;//.*;;' -e 's/[ \t]*$//' -e '/^$/d' \
		    "${files[@]}" > /tmp/exclude.cpp
	    else
		cp /dev/null /tmp/exclude.cpp
	    fi
	    if test -s "/tmp/exclude.cpp" ; then
		cat "$RUN_DIR/version_info.cpp" /tmp/exclude.cpp | \
		    cpp -undef -I "$FS_CFG_ROOT/$FS/cfg" | \
		    sed -e 's/#.*//' -e 's/[ \t]*$//' -e '/^$/d' \
			> /tmp/exclude
	    fi
	    if test -s "/tmp/exclude" ; then
		EXSET=$(sort -u "/tmp/exclude")
		bash ./check -n $EXSET | \
		    sed -e '1,/^$/d' -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d' | \
		    LC_ALL=C sort -u > "$RESULT_BASE/exclude"
		AEX="-E $RESULT_BASE/exclude"
	    fi
        fi
	rm -f "$RESULT_BASE/exclude-opt"
	if test -f "$FS_CFG_ROOT/$FS/exclude-opt" ; then
	    AEX="$AEX $(cat "$FS_CFG_ROOT/$FS/exclude-opt")"
	    cat "$FS_CFG_ROOT/$FS/exclude-opt" >> "$RESULT_BASE/exclude-opt"
	fi
	if test -f "$FS_CFG_ROOT/$FS/cfg/exclude-opt" ; then
	    AEX="$AEX $(cat "$FS_CFG_ROOT/$FS/cfg/exclude-opt")"
	    cat "$FS_CFG_ROOT/$FS/cfg/exclude-opt" >> "$RESULT_BASE/exclude-opt"
	fi
	if test -f /tmp/exclude-tests ; then
	    AEX="$AEX -E /tmp/exclude-tests"
	fi
	if test ! -f "$RESULT_BASE/tests-to-run" ; then
	    case "$FSTYP" in
		ext2|ext3|ext4)
		    tests_regexp="ext4"
		    ;;
		*)
		    tests_regexp="$FSTYP"
	    esac
	    tests_regexp="^($tests_regexp|shared|generic|perf|selftest)"
	    ./check -n $FSTESTSET 2> /tmp/tests-to-run.stderr > /tmp/tests-to-run
	    ret="$?"
	    if test "$ret" -gt 0 ; then
		check_reason=$(sed -E -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' \
		    -e '/^$/d' \
		    -e '/^(SECTION|RECREATING|FSTYP|PLATFORM|MKFS_OPTIONS|MOUNT_OPTIONS)[[:space:]]+--/d' \
		    /tmp/tests-to-run | tail -n 1)
		if test -z "$check_reason" ; then
		    check_reason=$(sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' \
			-e '/^$/d' /tmp/tests-to-run.stderr | tail -n 1)
		fi
		echo "Exit status $ret" >> /tmp/tests-to-run.stderr
		echo "Failed to run ./check -n $FSTESTSET"
		cat /tmp/tests-to-run /tmp/tests-to-run.stderr > /tmp/tests-to-run.debug
		cp /tmp/tests-to-run.debug "$RESULT_BASE/tests-to-run.debug"
		cat /tmp/tests-to-run.debug
		clear_pool_devs
		if test -n "$check_reason" ; then
		    record_config_error "./check -n $FSTESTSET failed (exit status $ret): $check_reason"
		else
		    record_config_error "./check -n $FSTESTSET failed (exit status $ret)"
		fi
		continue
	    fi
	    echo "Exit status $ret" >> /tmp/tests-to-run.stderr
	    sed -e '1,/^$/d' -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d' < /tmp/tests-to-run | \
		grep -E "$tests_regexp" | \
		LC_ALL=C sort -u > "$RESULT_BASE/tests-to-run"
	    nr_tests=$(wc -l < "$RESULT_BASE/tests-to-run")
	    if test "$nr_tests" -ne 1
	    then
		nr_tests="$nr_tests tests"
	    else
		nr_tests="$nr_tests test"
	    fi
	    echo -n "BEGIN TEST $TC ($nr_tests): $TESTNAME " ; date
	    logger "BEGIN TEST $TC: $TESTNAME "
	    echo DEVICE: $TEST_DEV
	    show_mkfs_opts
	    show_mount_opts
	fi
	gce_run_hooks fs-config-begin $TC
	if test -n "$RUN_ON_GCE" -a ! -s "$RESULT_BASE/check.time" ; then
	    fetch_config_test_times "$FS" "$TC" "$RESULT_BASE"
	fi
	RPT_START=1
	if test -f "$RESULT_BASE/rpt_status"; then
	    RPT_START=$(cat "$RESULT_BASE/rpt_status" | sed 's:/.*::g')
	fi
	for j in $(seq $RPT_START $RPT_COUNT) ; do
	    echo "$j/$RPT_COUNT" > "$RESULT_BASE/rpt_status"
	    test -x "$XFSTESTS_DIR/bin/syncfs" && "$XFSTESTS_DIR/bin/syncfs" "$RESULT_BASE"
	    gce_run_hooks pre-xfstests $TC $j
	    if test -n "$RUN_ONCE" ; then
		last_test=
		last_test_elapsed=0
		if test -f "$RESULTS/preempted"
		then
		    rm -f "$RESULTS/preempted"
		    if test -f "$RESULT_BASE/completed"
		    then
			# Backup and restart the test that was interrupted
			head -n -2 "$RESULT_BASE/completed" > /tmp/completed
			mv /tmp/completed "$RESULT_BASE/completed"
		    fi
		    rm -f "$RESULT_BASE/last-test-start"
		    last_test="preempted"
		elif test -f "$RESULT_BASE/completed"
		then
		    last_test="$(tail -n 1 "$RESULT_BASE/completed" | awk '{print $1}')"
		    if test -n "$last_test" ; then
			last_test_elapsed="$(get_test_elapsed_time "$last_test" "$(get_boot_time)")"
		    fi
		else
		    touch "$RESULT_BASE/completed"
		fi
		if test -n "$last_test"
		then
		    record_test_error --time "$last_test_elapsed" "$last_test"
		fi
		rm -f "$RESULT_BASE/last-test-start"
		test -x "$XFSTESTS_DIR/bin/syncfs" && "$XFSTESTS_DIR/bin/syncfs" "$RESULT_BASE"
		sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d' \
		    "$RESULT_BASE/tests-to-run" | LC_ALL=C sort -u > /tmp/all-tests-to-run
		sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d' \
		    "$RESULT_BASE/completed" | LC_ALL=C sort -u > /tmp/completed
		LC_ALL=C comm -23 /tmp/all-tests-to-run /tmp/completed \
		     > /tmp/tests-to-run
	    else
		cp "$RESULT_BASE/tests-to-run" /tmp/tests-to-run
	    fi
	    if test -s /tmp/tests-to-run
	    then
		echo ./check -R $report_fmt $fail_test_loop $check_loop_flag \
		     -T $EXTRA_OPT $AEX $TEST_SET_EXCLUDE \
		     $(cat /tmp/tests-to-run) \
		     >> "$RESULT_BASE/check-cmd"
		bash ./check -R $report_fmt $fail_test_loop $check_loop_flag \
		     -T $EXTRA_OPT $AEX $TEST_SET_EXCLUDE \
		     $(cat /tmp/tests-to-run)
		check_ret=$?
		had_result_xml=
		test -f "$RESULT_BASE/result.xml" && had_result_xml=yes
		copy_xunit_results "$FS_PREFIX$FS/$TC"
		copy_ret=$?
		if test -z "$had_result_xml" -o "$copy_ret" -ne 0 -o ! -f "$RESULT_BASE/results.xml" ; then
		    record_config_error "./check exited (status $check_ret) without producing valid results.xml"
		fi
	    else
		echo "No tests to run"
		record_empty_config "$FS_PREFIX$FS/$TC"
	    fi
	    test -n "$RUN_ON_GCE" && "$GCE_LOGGER" "post-test cleanup"
	    gce_run_hooks post-xfstests $TC $j
	    rm -f "$RESULT_BASE/completed" "$RESULT_BASE/last-test-start"
	    umount "$TEST_DEV" >& /dev/null
	    check_filesystem "$TEST_DEV" >& $RESULT_BASE/fsck.out
	    if test $? -gt 0 ; then
		cat $RESULT_BASE/fsck.out
	    fi
	done
	rm -f "$RESULT_BASE/rpt_status"
	if test -n "$RUN_ON_GCE"
	then
	    upload_config_test_times "$FS" "$TC" "$RESULT_BASE"
	fi
	if test ! -f /.dockerenv -a -w /proc/sys/vm/drop_caches ; then
	    echo 3 > /proc/sys/vm/drop_caches
	fi
	[ -r /proc/slabinfo ] && cp /proc/slabinfo "$RESULT_BASE/slabinfo.after"
	[ -r /proc/meminfo ] && cp /proc/meminfo "$RESULT_BASE/meminfo.after"
	free -m
	gce_run_hooks fs-config-end $TC
	umount "$TEST_DIR" >& /dev/null
	umount "$SCRATCH_MNT" >& /dev/null
	clear_pool_devs
	if test -x "$BIN_DIR/test-dir-debris" -a -s "$RESULT_BASE/test-dir-usage" ; then
	    "$BIN_DIR/test-dir-debris" "$RESULT_BASE/test-dir-usage" \
		> "$RESULT_BASE/test-dir-usage.summary" 2>/dev/null || true
	fi
	_mark_config_completed "$FS_PREFIX$FS/$TC"
	echo -n "END TEST: $TESTNAME " ; date
	logger "END TEST $TC: $TESTNAME "
done

runtests_after_tests

"$BIN_DIR/gen_results_summary" "$RESULTS" \
	--merge_file "$MERGED_XML" \
	--output_file "$RESULTS/report" \
	--check_failure
summary_ret=$?

echo "-------------------- Summary report"

if test -f "$RESULTS/report" ; then
    cat "$RESULTS/report"
else
    echo "ERROR: No summary report generated (gen_results_summary exit $summary_ret)"
fi

if test -z "$NO_TRUNCATE" ; then
    "$BIN_DIR/truncate-test-files" "$RESULTS"
fi

runtests_save_results_tar
exit_code=0
if test "$summary_ret" -ne 0 -o ! -s "$MERGED_XML" -o -e "$RESULTS/report.failed" ; then
    exit_code=1
else
    err_count=$("$BIN_DIR/get_error_count" "$MERGED_XML" 2>/dev/null)
    err_rc=$?
    if test "$err_rc" -ne 0 || ! [[ "$err_count" =~ ^[0-9]+$ ]] || test "$err_count" -gt 0 ; then
	exit_code=1
    fi
fi
echo "$exit_code" > "$RETDIR/exit_code"
