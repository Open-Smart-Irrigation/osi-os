include $(TOPDIR)/rules.mk

PKG_NAME:=osi-edge
PKG_VERSION:=1.0.0
PKG_RELEASE:=1
PKG_LICENSE:=MIT

# The gateway executable is supplied prebuilt: the recipe stages and checks
# it and does not compile Go.
OSI_EDGE_BINARY?=
OSI_EDGE_PACKAGE_DIR:=$(TOPDIR)/../edge/package
OSI_EDGE_GOARCH:=$(if $(filter aarch64,$(ARCH)),arm64,$(if $(filter arm,$(ARCH)),arm,unsupported))
# The GUI, its nginx locations and the ordered migration manifest are read
# from files that already exist in the repository. None of them moves.
OSI_FEED_DIR:=$(TOPDIR)/../feeds/chirpstack-openwrt-feed
OSI_GUI_SOURCE_DIR:=$(OSI_FEED_DIR)/apps/node-red/files/gui
OSI_NGINX_SOURCE:=$(OSI_FEED_DIR)/apps/node-red/files/node-red.nginx
OSI_MANIFEST_SOURCE:=$(TOPDIR)/../database/migrations/ordered/CHECKSUMS.json

PKG_FILE_DEPENDS:=$(OSI_EDGE_BINARY) \
	$(OSI_EDGE_PACKAGE_DIR)/verify-binary.sh \
	$(OSI_EDGE_PACKAGE_DIR)/files/etc/init.d/osi-edge \
	$(OSI_EDGE_PACKAGE_DIR)/files/usr/sbin/osi-backend \
	$(OSI_NGINX_SOURCE) $(OSI_MANIFEST_SOURCE) \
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
 The OSI edge backend: the prebuilt executable with its init script and backend
 tool, the GUI with its nginx locations, and the ordered migration manifest
 that the farm boot reads.
endef

define Build/Prepare
	$(INSTALL_DIR) $(PKG_BUILD_DIR)
	test -n "$(OSI_EDGE_BINARY)" && test -f "$(OSI_EDGE_BINARY)"
	test -f "$(OSI_GUI_SOURCE_DIR)/index.html"
	test -f "$(OSI_NGINX_SOURCE)" && test -f "$(OSI_MANIFEST_SOURCE)"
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
	$(INSTALL_DIR) $(1)/etc/init.d $(1)/usr/sbin
	$(INSTALL_BIN) $(OSI_EDGE_PACKAGE_DIR)/files/etc/init.d/osi-edge $(1)/etc/init.d/osi-edge
	$(INSTALL_BIN) $(OSI_EDGE_PACKAGE_DIR)/files/usr/sbin/osi-backend $(1)/usr/sbin/osi-backend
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
	$(INSTALL_DATA) $(OSI_MANIFEST_SOURCE) $(1)/usr/share/osi-edge/CHECKSUMS.json
endef

$(eval $(call BuildPackage,osi-edge))
