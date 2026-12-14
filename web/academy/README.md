# OSI Academy

Open `index.html` in a browser. Keep the folder together to use the course offline.
A static web host can serve the same files. No build step or gateway is required.
The external reference links need internet access.

Choose **Farmer** to follow a prepared kit from the bench to a field check.
**Technician** includes first boot and troubleshooting. **Professional** adds
sampling decisions, calculations and a field trial. Switch levels in the header.
Each path has 14 lessons. Pass the knowledge check to mark a lesson complete.
Gateway, valve, refill and scheduling lessons also require a practice task first.
Practice outside a lesson lets you rehearse without changing your progress.
Completion records work in the course. Arrange supervised commissioning on
the actual equipment before handing over control of a farm.

Before going offline, download the factory image and get the initial access
details from Path A in the main README. The worked build uses a Pi 4B with
a Seeed WM1302 SPI module and EU868 equipment. For a different kit, take the
matching installation guide and confirm the regional plan with the installer.

Progress and wiki bookmarks stay in the current browser when local storage is
available. Private browsing, opening a copy from a different location or clearing
site data can leave you with a fresh path. The exercises use sample readings and
cannot send commands to a farm.

## Teaching sources

- [Factory image and first boot](../../README.md#path-a--flash-the-osi-os-image)
  and [radio setup](../../docs/build/rpi5-full-osi-image.md).
- [Device and zone labels](../react-gui/public/locales/en/devices.json)
  and [Data and History labels](../react-gui/public/locales/en/history.json).
- [OSI tension conversion](../../docs/contracts/matric-potential/v1.md).
- [University of Minnesota Extension on sensor placement](https://extension.umn.edu/natural-resources/conservation/agricultural-soil-and-water/irrigation/soil-moisture-sensors-for-irrigation-scheduling)
  and [USDA NRCS on cover crop termination](https://www.nrcs.usda.gov/sites/default/files/2025-04/Cover_Crop_Termination-FS_0.pdf).
- [Seeed WM1302 hardware](https://wiki.seeedstudio.com/WM1302_module/)
  and [ChirpStack setup](https://www.chirpstack.io/docs/chirpstack-gateway-os/getting-started.html).
- [KIWI activation, section 3.1](https://tektelic.com/wp-content/uploads/TEKTELIC_KIWI_User-Guide.pdf)
  and [WATERMARK preparation](https://www.irrometer.com/old/basics.html).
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
```

Set `CHROME` to use an existing Chromium executable instead of installing one.
The test opens local files in an isolated browser profile.

DM Sans is bundled under the [SIL Open Font License](font-license.txt).
