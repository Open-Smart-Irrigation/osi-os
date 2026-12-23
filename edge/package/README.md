# Go edge binary staging

The `osi-edge` init script expects `/usr/bin/osi-edge`. The staging-only recipe is `openwrt/package/utils/osi-edge/Makefile`. It accepts an explicit prebuilt executable through the build variable `OSI_EDGE_BINARY`; it does not compile Go or select a package in either image profile. `PKG_VERSION=1.0.0` is the 1.0 version string; it does not make the staged package an approved product release.

During package installation, the recipe checks the exact staged executable before copying the unchanged service files. Every nonzero verifier status fails packaging. OpenWrt `ARCH=arm` maps to Go `arm`, and `ARCH=aarch64` maps to `arm64`; other targets are refused. A host `go` command must be available on the build PATH for metadata inspection. The verifier is host-only and is not installed on the gateway.

```sh
edge/package/verify-binary.sh "$staging/usr/bin/osi-edge" "$target_goarch"
```

The check reads the Go executable's build metadata. It rejects `eventtrace` and refuses a binary whose package path, module or Linux target cannot be established. Source paths assume the repository layout: OpenWrt at `openwrt/` and canonical service files at `edge/package/files/` beside it. The supplied binary and canonical verifier/service files participate in the package input stamp.

The package installs the binary, the `osi-edge` init script and the 0.9 migration manifest (`database/migrations/ordered/CHECKSUMS.json`, staged at `/usr/share/osi-edge/CHECKSUMS.json`). The binary checks that manifest and the image seed at `/usr/share/db/farming.db` against the digests it pins and refuses to open the farm database if either differs. Go is the only backend: there is no backend selector, Node boot runner or Node-RED fallback. The init script also offers `provision_fresh` and `provision_import`, which run `osi-edge provision fresh` and `osi-edge provision import-key-only` with the resolved gateway identity. `provision_fresh` refuses on every imported card. `provision_import` runs only on an imported card whose state is `started`, and only for a caller that names stage A; until the import is confirmed the init script takes the identity from the copied settings and does not ask the identity helper. The recipe adds no profile entry, custom post-install hook or activation command. Package dependencies and target execution are not qualified by a source-only staging review. A real cross-build, package assembly and matched Pi image verification remain B1 gates.
