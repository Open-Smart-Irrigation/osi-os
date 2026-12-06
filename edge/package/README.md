# Go edge binary staging

The `osi-edge` init script expects `/usr/bin/osi-edge`. This tree has service files and host tests. The full Pi image build selects a profile with `make switch-env` before OpenWrt assembles the image. An `osi-edge` package recipe or profile overlay that installs the Go executable has yet to be wired into that build.

When the recipe is added, invoke the check on the staged executable before creating the package or rootfs image. Treat every nonzero status as a packaging failure. Use the target recipe's Go architecture and the host Go toolchain.

```sh
edge/package/verify-binary.sh "$staging/usr/bin/osi-edge" "$target_goarch"
```

The check reads the Go executable's build metadata. It rejects `eventtrace` and refuses a binary whose package path, module or Linux target cannot be established. The future osi-edge gateway recipe must run `verify-binary.sh` on the exact staged artifact before image assembly. The standalone check can be tested with cross-built Linux ARM binaries from a host. Gateway image protection remains unproven pending integration into a real packaging recipe.
