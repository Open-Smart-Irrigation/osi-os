include $(TOPDIR)/rules.mk

PKG_NAME:=osi-edge
PKG_VERSION:=0
PKG_RELEASE:=1
PKG_LICENSE:=MIT

# Staging only: an explicitly supplied, prebuilt gateway executable.
OSI_EDGE_BINARY?=
OSI_EDGE_PACKAGE_DIR:=$(TOPDIR)/../edge/package
# The 0.9 migration manifest the binary checks the image's seed
# (/usr/share/db/farming.db) against. The binary pins its digest and refuses
# to open the farm database if the staged copy differs.
OSI_EDGE_RELEASE_MANIFEST:=$(TOPDIR)/../database/migrations/ordered/CHECKSUMS.json
OSI_EDGE_GOARCH:=$(if $(filter aarch64,$(ARCH)),arm64,$(if $(filter arm,$(ARCH)),arm,unsupported))

PKG_FILE_DEPENDS:=$(OSI_EDGE_BINARY) \
	$(OSI_EDGE_PACKAGE_DIR)/verify-binary.sh \
	$(OSI_EDGE_PACKAGE_DIR)/files/etc/init.d/osi-edge \
	$(OSI_EDGE_RELEASE_MANIFEST)

include $(INCLUDE_DIR)/package.mk

# Keep the checked prebuilt bytes intact during package assembly.
RSTRIP:=:
STRIP:=:

define Package/osi-edge
  SECTION:=utils
  CATEGORY:=Utilities
  TITLE:=OSI edge backend (staging prerequisite)
  DEPENDS:=@(arm||aarch64) +ca-bundle +flock +uci +procd
endef

define Package/osi-edge/description
 Stages a supplied OSI edge executable, its service file and the 0.9
 migration manifest. The Go backend is the only backend; there is no
 selector. Does not qualify an image for activation.
endef

define Build/Prepare
	$(INSTALL_DIR) $(PKG_BUILD_DIR)
	test -n "$(OSI_EDGE_BINARY)" && test -f "$(OSI_EDGE_BINARY)"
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
	$(INSTALL_DIR) $(1)/usr/share/osi-edge
	$(INSTALL_DATA) $(OSI_EDGE_RELEASE_MANIFEST) $(1)/usr/share/osi-edge/CHECKSUMS.json
endef

$(eval $(call BuildPackage,osi-edge))
