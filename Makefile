SCRIPTS =	android-xfstests \
		gce-xfstests \
		kvm-xfstests \
		qemu-xfstests

KBUILD_SCRIPTS = kbuild kbuild32 install-kconfig
GEN_SCRIPT = ./run-fstests/util/gen_script

XFSTESTS_TESTS_DIR ?= fstests-bld/xfstests/tests
XFSTESTS_GROUP_DOC ?= fstests-bld/xfstests-dev/doc/group-names.txt

bindir= $(HOME)/bin
completiondir= $(HOME)/.local/share/bash-completion/completions

.PHONY: all clean install update-groups

all: $(SCRIPTS) $(KBUILD_SCRIPTS)

clean:
	rm -f $(SCRIPTS) $(KBUILD_SCRIPTS)

update-groups:
	@set -e; \
	set -- "$(XFSTESTS_TESTS_DIR)"; \
	if test -f "$(XFSTESTS_GROUP_DOC)" ; then \
		set -- --doc "$(XFSTESTS_GROUP_DOC)" "$$@"; \
	fi; \
	./run-fstests/util/gen-group-index "$$@" \
		> run-fstests/util/xfstests-groups.tmp; \
	mv run-fstests/util/xfstests-groups.tmp run-fstests/util/xfstests-groups

install: $(SCRIPTS) $(KBUILD_SCRIPTS)
	mkdir -p $(DESTDIR)$(bindir)
	for i in $(SCRIPTS) $(KBUILD_SCRIPTS) ; do \
		rm -f $(DESTDIR)$(bindir)/$$i ; \
		install $$i $(DESTDIR)$(bindir)/$$i; \
	done
	mkdir -p $(DESTDIR)/$(completiondir)
	ln -sf "$$(pwd)/run-fstests/bash-completion" $(DESTDIR)/$(completiondir)/_xfstests-bld
	for i in $(SCRIPTS) $(KBUILD_SCRIPTS) ; do \
		ln -sf _xfstests-bld $(DESTDIR)/$(completiondir)/$$i ; \
	done


$(SCRIPTS): %: run-fstests/%.sh.in Makefile
	$(GEN_SCRIPT) $< $@
	chmod +x $@

$(KBUILD_SCRIPTS): %: kernel-build/%.sh.in Makefile
	$(GEN_SCRIPT) $< $@
	chmod +x $@
