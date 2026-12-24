include $(TOPDIR)/rules.mk

PKG_NAME:=osi-edge
PKG_VERSION:=1.0.0
# Raise this by one for every later package of the same version that leaves the
# build: apk orders 1.0.0-r1 < 1.0.0-r2. A new PKG_VERSION starts at 1 again.
PKG_RELEASE:=1
PKG_LICENSE:=MIT

# The gateway executable is supplied prebuilt: the recipe stages and checks
# it and does not compile Go.
OSI_EDGE_BINARY?=
OSI_EDGE_PACKAGE_DIR:=$(TOPDIR)/../edge/package
# The 0.9 migration manifest the binary checks the image's seed
# (/usr/share/db/farming.db) against. The binary pins its digest and refuses
# to open the farm database if the staged copy differs.
OSI_EDGE_RELEASE_MANIFEST:=$(TOPDIR)/../database/migrations/ordered/CHECKSUMS.json
OSI_EDGE_GOARCH:=$(if $(filter aarch64,$(ARCH)),arm64,$(if $(filter arm,$(ARCH)),arm,unsupported))
# The GUI and its nginx locations are read, as the manifest is, from files
# that already exist in the repository. None of them moves.
OSI_FEED_DIR:=$(TOPDIR)/../feeds/chirpstack-openwrt-feed
OSI_GUI_SOURCE_DIR:=$(OSI_FEED_DIR)/apps/node-red/files/gui
OSI_NGINX_SOURCE:=$(OSI_FEED_DIR)/apps/node-red/files/node-red.nginx

PKG_FILE_DEPENDS:=$(OSI_EDGE_BINARY) \
	$(OSI_EDGE_PACKAGE_DIR)/verify-binary.sh \
	$(OSI_EDGE_PACKAGE_DIR)/files/etc/init.d/osi-edge \
	$(OSI_NGINX_SOURCE) $(OSI_EDGE_RELEASE_MANIFEST) \
	$(shell find $(OSI_GUI_SOURCE_DIR) -type f 2>/dev/null)

include $(INCLUDE_DIR)/package.mk

# Keep the checked prebuilt bytes intact during package assembly.
RSTRIP:=:
STRIP:=:

define Package/osi-edge
  SECTION:=utils
  CATEGORY:=Utilities
  TITLE:=OSI edge backend
  DEPENDS:=@(arm||aarch64) +ca-bundle +flock +uci +procd +nginx
endef

define Package/osi-edge/description
 The OSI edge backend: the prebuilt executable with its init script, the GUI
 with its nginx locations, and the 0.9 migration manifest that the farm boot
 reads. The Go backend is the only backend; there is no selector. Staging
 does not qualify an image for activation.
endef

# After an upgrade the package system calls start, and procd leaves a running
# service alone when its command and environment are the same: the old program
# would run on. So an upgrade stops the service first, as the feed's privoxy
# does, and waits for its end: stop returns before that, and the new program
# needs the port and the database. apk goes on when this script fails, so it
# proves nothing: whoever updates a gateway checks the stop and the new program.
define Package/osi-edge/preinst
#!/bin/sh
[ -n "$${IPKG_INSTROOT}" ] && exit 0
[ "$${PKG_UPGRADE}" = "1" ] || exit 0
/etc/init.d/osi-edge stop >/dev/null 2>&1
n=0
while pidof osi-edge >/dev/null && [ "$$n" -lt 30 ]; do sleep 1; n=$$((n+1)); done
exit 0
endef

define Build/Prepare
	$(INSTALL_DIR) $(PKG_BUILD_DIR)
	test -n "$(OSI_EDGE_BINARY)" && test -f "$(OSI_EDGE_BINARY)"
	test -f "$(OSI_GUI_SOURCE_DIR)/index.html"
	test -f "$(OSI_NGINX_SOURCE)" && test -f "$(OSI_EDGE_RELEASE_MANIFEST)"
	$(INSTALL_BIN) "$(OSI_EDGE_BINARY)" "$(PKG_BUILD_DIR)/osi-edge"
endef

define Build/Configure
endef

define Build/Compile
endef

define Package/osi-edge/install
	$(INSTALL_DIR) $(1)/usr/bin
	$(INSTALL_BIN) $(PKG_BUILD_DIR)/osi-edge $(1)/usr/bin/osi-edge
	$(SHELL) "$(OSI_EDGE_PACKAGE_DIR)/verify-binary.sh" "$(1)/usr/bin/osi-edge" "$(OSI_EDGE_GOARCH)"
	$(INSTALL_DIR) $(1)/etc/init.d
	$(INSTALL_BIN) $(OSI_EDGE_PACKAGE_DIR)/files/etc/init.d/osi-edge $(1)/etc/init.d/osi-edge
	# The service reads its ChirpStack ids from this directory: a real
	# directory on the writable overlay, private to root.
	$(INSTALL_DIR) $(1)/srv/node-red
	chmod 0700 $(1)/srv/node-red
	# The GUI and its nginx locations from the same sources, to the same
	# destinations, as the Node-RED package installs them.
	$(INSTALL_DIR) $(1)/usr/lib/node-red/gui
	$(CP) $(OSI_GUI_SOURCE_DIR)/* $(1)/usr/lib/node-red/gui/
	# Readable whatever mode the checkout gave the sources.
	chmod -R u=rwX,go=rX $(1)/usr/lib/node-red/gui
	$(INSTALL_DIR) $(1)/etc/nginx/conf.d
	$(INSTALL_DATA) $(OSI_NGINX_SOURCE) $(1)/etc/nginx/conf.d/node-red.locations
	$(INSTALL_DIR) $(1)/usr/share/osi-edge
	$(INSTALL_DATA) $(OSI_EDGE_RELEASE_MANIFEST) $(1)/usr/share/osi-edge/CHECKSUMS.json
endef

$(eval $(call BuildPackage,osi-edge))
