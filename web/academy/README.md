# OSI Academy

Open `index.html` in a browser. Keep the folder together to use the course offline.
A static web host can serve the same files. No build step or gateway is required.
The external reference links need internet access.

## Take the course to a phone

Use the single HTML file if the phone cannot load a folder of linked files.
From the repository root, make it with Node.js 22. No packages are required.

```sh
node web/academy/standalone.cjs > web/academy/OSI-Academy.html
```

Copy `OSI-Academy.html` to the device and open it in a browser that runs
JavaScript from local files. Test in airplane mode before leaving coverage.
On an Android 15 emulator in airplane mode, opening the file from Downloads
in Chrome 124 preserved progress after closing and reopening Chrome. Android
HTML Viewer blocked scripts. It opened the read-only field guide instead.
The guide includes the same procedures and handovers. Quizzes, labs, search
and saved progress need a browser.

Phone file viewers vary. On an iPhone or another device that only previews
the file, use the guide if it renders. For all interactive features, open
the course in a browser from a trusted static host on the farm network.
That route needs a connection to the host. Physical phones were not tested.

## Choose a path

Choose **Farmer** to follow a prepared kit from the bench to a field check.
**Technician** includes first boot and troubleshooting. **Professional** adds
sampling decisions, calculations and a field trial. Switch levels in the header.
Times estimate study only. Allow extra time to install and observe equipment.
Each path has 18 lessons. Pass the knowledge check to mark a lesson complete.
Gateway, valve, refill and scheduling lessons also require a practice task first.
Practice outside a lesson lets you rehearse without changing your progress.
At the end of each path, open the field handover in Practice. Demonstrate
the four tasks for your role. Arrange supervised commissioning on
the actual equipment before handing over control of a farm.

Before going offline, download the factory image and get the initial access
details from Path A in the main README. The worked build uses a Pi 4B with
a Seeed WM1302 SPI module and EU868 equipment. A second set of steps covers
the RAK2287 SPI kit. For a different kit, take the
matching installation guide and confirm the regional plan with the installer.

Progress and wiki bookmarks stay in the current browser when local storage is
available. Private browsing, opening a copy from a different location or clearing
site data can leave you with a fresh path. The exercises use sample readings and
cannot send commands to a farm.

## Field examples

Each path includes four short field problems. Follow a missing sensor report,
compare drippers along a row, decide what rain reached the roots of tomatoes
and count the soil covered by maize stalks. Open the explanation after you
have made your own call. All four examples also work in the read-only guide.

## Teaching sources

- [University of California on testing drip uniformity](https://ucanr.edu/site/maintenance-microirrigation-systems/surface-drip-tubing-distribution-uniformity-measures).
- [FAO on effective rainfall](https://www.fao.org/4/S2022E/s2022e03.htm).
- [Iowa State University Extension on measuring crop residue](https://crops.extension.iastate.edu/encyclopedia/methods-measuring-crop-residue).
  The exercise uses 100 points on a metric tape. The ten-knot version is for practice.

- Device lists vary by router. The worked examples use [Huawei AI Life](https://consumer.huawei.com/en/support/content/en-us15806342/),
  [TP-Link Deco M5](https://www.tp-link.com/us/support/faq/3036/) and
  [TP-Link TL-WR842ND v2](https://static.tp-link.com/resources/document/TL-WR842ND_V2_UG.pdf#page=57).
- [OpenWrt wireless join screen at the pinned LuCI revision](https://raw.githubusercontent.com/openwrt/luci/2ac26e56cc55102cb10e7b0867c2b78e0f6d5fd8/modules/luci-mod-network/htdocs/luci-static/resources/view/network/wireless.js)
  and [Concentratord controls](../../feeds/chirpstack-openwrt-feed/chirpstack/luci-app-chirpstack-concentratord/htdocs/luci-static/resources/chirpstack-concentratord.js).
- [Factory image and first boot](../../README.md#path-a--flash-the-osi-os-image)
  and [radio setup](../../docs/build/rpi5-full-osi-image.md).
- [Device and zone labels](../react-gui/public/locales/en/devices.json)
  and [Data and History labels](../react-gui/public/locales/en/history.json).
- [Daily check time zone](../../docs/operations/daily-check-zone.md).
- [Gateway defaults](../react-gui/public/locales/en/settings.json) and
  [rainfall instruments](../../docs/contracts/rainfall/README.md).
- [OSI tension conversion](../../docs/contracts/matric-potential/v1.md).
- [University of Minnesota Extension on sensor placement](https://extension.umn.edu/natural-resources/conservation/agricultural-soil-and-water/irrigation/soil-moisture-sensors-for-irrigation-scheduling)
  and [USDA NRCS on cover crop termination](https://www.nrcs.usda.gov/sites/default/files/2025-04/Cover_Crop_Termination-FS_0.pdf).
- [RAK2287 hardware](https://docs.rakwireless.com/product-categories/wislink/rak2287/installation-guide/).
- [Seeed WM1302 hardware](https://wiki.seeedstudio.com/WM1302_module/)
  and [ChirpStack setup](https://www.chirpstack.io/docs/chirpstack-gateway-os/getting-started.html).
- [KIWI activation, section 3.1](https://tektelic.com/wp-content/uploads/TEKTELIC_KIWI_User-Guide.pdf)
  and [WATERMARK preparation](https://www.irrometer.com/basics.html).
- [Valve control and schedule labels](../react-gui/public/locales/en/valves.json)
  and [timed operation](../../.claude/skills/osi-agronomy-sensors-reference/references/strega-valves.md).
- [Virginia Cooperative Extension on refill points, Table 1a](https://www.pubs.ext.vt.edu/content/pubs_ext_vt_edu/en/BSE/BSE-339/BSE-339.html).
- [USDA NRCS on infiltration](https://www.nrcs.usda.gov/sites/default/files/2022-10/Soil%20Infiltration.pdf)
  and [Minnesota Extension on living cover](https://extension.umn.edu/agriculture/crop-production/cover-crops/planting-green-in-minnesota-crops).
  The ring exercise uses rounded metric dimensions. A 15 cm inside diameter
  and 25 mm of water give about 442 mL.

## Browser check

The browser check uses the dashboard’s pinned Playwright dependency. From
the repository root with Node.js 22 and npm 10, run

```sh
cd web/react-gui
npm ci
npx playwright install chromium
NODE_PATH="$PWD/node_modules" node ../academy/academy.test.cjs
NODE_PATH="$PWD/node_modules" node ../academy/academy.test.cjs ../academy/OSI-Academy.html
```

Set `CHROME` to use an existing Chromium executable instead of installing one.
The second run checks the single file generated above. The test opens local files in an isolated browser profile.

DM Sans is bundled under the [SIL Open Font License](font-license.txt).
