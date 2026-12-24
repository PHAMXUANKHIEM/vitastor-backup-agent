VERSION ?= 0.1.0
GO ?= go
OUT ?= build
NAME := vitastor-backup-agent
BINARY := $(abspath $(OUT))/$(NAME)
DEB_ROOT := $(abspath $(OUT))/deb
RPM_ROOT := $(abspath $(OUT))/rpm

.PHONY: build test deb rpm

build:
	install -d "$(OUT)"
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o "$(BINARY)" .

test:
	$(GO) test ./...

deb: build
	install -d "$(DEB_ROOT)/DEBIAN"
	install -m 0755 packaging/deb-postinst "$(DEB_ROOT)/DEBIAN/postinst"
	install -m 0755 packaging/deb-prerm "$(DEB_ROOT)/DEBIAN/prerm"
	install -Dm0755 "$(BINARY)" "$(DEB_ROOT)/usr/bin/$(NAME)"
	install -Dm0644 "packaging/$(NAME).service" "$(DEB_ROOT)/usr/lib/systemd/system/$(NAME).service"
	install -Dm0644 packaging/sysusers.conf "$(DEB_ROOT)/usr/lib/sysusers.d/$(NAME).conf"
	install -Dm0644 packaging/tmpfiles.conf "$(DEB_ROOT)/usr/lib/tmpfiles.d/$(NAME).conf"
	sed -e 's/@VERSION@/$(VERSION)/' -e "s/@ARCH@/$$(dpkg --print-architecture)/" \
		packaging/deb-control > "$(DEB_ROOT)/DEBIAN/control"
	dpkg-deb --root-owner-group --build "$(DEB_ROOT)" "$(abspath $(OUT))"

rpm: build
	install -d "$(RPM_ROOT)/SOURCES" "$(RPM_ROOT)/tmp"
	install -m 0755 "$(BINARY)" "$(RPM_ROOT)/SOURCES/$(NAME)"
	install -m 0644 packaging/$(NAME).service packaging/sysusers.conf packaging/tmpfiles.conf "$(RPM_ROOT)/SOURCES/"
	rpmbuild -bb --define "_topdir $(RPM_ROOT)" --define "_tmppath $(RPM_ROOT)/tmp" \
		--define "agent_version $(VERSION)" packaging/$(NAME).spec
