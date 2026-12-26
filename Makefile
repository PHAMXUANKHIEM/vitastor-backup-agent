VERSION ?= 0.5.0
GO ?= go
OUT ?= build
# deb: amd64 or i386. exe: amd64 or 386.
ARCH ?= amd64
NAME := vitastor-backup-agent
BINARY := $(abspath $(OUT))/$(NAME)
GOARCH := $(patsubst i386,386,$(ARCH))
WINRES := GOOS= GOARCH= $(GO) run github.com/tc-hib/go-winres@v0.3.3
COMPILE := CGO_ENABLED=0 GOARCH=$(GOARCH) $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)"
DEB_ROOT := $(abspath $(OUT))/deb-$(ARCH)
RPM_ROOT := $(abspath $(OUT))/rpm

.PHONY: build test deb rpm exe packages

build:
	install -d "$(OUT)"
	$(COMPILE) -o "$(BINARY)" .

test:
	$(GO) test ./...

deb: build
	install -d "$(DEB_ROOT)/DEBIAN"
	install -m 0755 packaging/deb-postinst "$(DEB_ROOT)/DEBIAN/postinst"
	install -m 0755 packaging/deb-prerm "$(DEB_ROOT)/DEBIAN/prerm"
	install -Dm0755 "$(BINARY)" "$(DEB_ROOT)/usr/bin/$(NAME)"
	ln -sf "$(NAME)" "$(DEB_ROOT)/usr/bin/vita-agent"
	install -Dm0644 "packaging/$(NAME).service" "$(DEB_ROOT)/usr/lib/systemd/system/$(NAME).service"
	install -Dm0644 packaging/sysusers.conf "$(DEB_ROOT)/usr/lib/sysusers.d/$(NAME).conf"
	install -Dm0644 packaging/tmpfiles.conf "$(DEB_ROOT)/usr/lib/tmpfiles.d/$(NAME).conf"
	install -Dm0644 "packaging/$(NAME).desktop" "$(DEB_ROOT)/usr/share/applications/$(NAME).desktop"
	install -Dm0644 ui/logo.svg "$(DEB_ROOT)/usr/share/icons/hicolor/scalable/apps/$(NAME).svg"
	sed -e 's/@VERSION@/$(VERSION)/' -e 's/@ARCH@/$(ARCH)/' \
		packaging/deb-control > "$(DEB_ROOT)/DEBIAN/control"
	dpkg-deb --root-owner-group -Zxz --build "$(DEB_ROOT)" "$(abspath $(OUT))"

exe:
	install -d "$(OUT)"
	$(WINRES) make --in packaging/windows/winres.json --arch $(ARCH) --out rsrc \
		--product-version $(VERSION) --file-version $(VERSION)
	GOOS=windows $(COMPILE) -o "$(OUT)/$(NAME)_$(VERSION)_windows_$(ARCH).exe" .

packages:
	$(MAKE) deb ARCH=amd64
	$(MAKE) deb ARCH=i386
	$(MAKE) exe ARCH=amd64
	$(MAKE) exe ARCH=386

rpm: build
	install -d "$(RPM_ROOT)/SOURCES" "$(RPM_ROOT)/tmp"
	install -m 0755 "$(BINARY)" "$(RPM_ROOT)/SOURCES/$(NAME)"
	install -m 0644 packaging/$(NAME).service packaging/sysusers.conf packaging/tmpfiles.conf packaging/$(NAME).desktop ui/logo.svg "$(RPM_ROOT)/SOURCES/"
	rpmbuild -bb --define "_topdir $(RPM_ROOT)" --define "_tmppath $(RPM_ROOT)/tmp" \
		--define "agent_version $(VERSION)" packaging/$(NAME).spec
