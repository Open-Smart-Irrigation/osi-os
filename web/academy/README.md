# OSI Academy

Open `index.html` in a browser. Keep the folder together to use the course offline.
A static web host can serve the same files. No build step or gateway is required.
The external reference links need internet access.

Choose **Farmer** to follow a prepared kit from the bench to a field check.
**Technician** includes first boot and troubleshooting. **Professional** adds
sampling decisions, calculations and a field trial. Switch levels in the header.
Each level has nine knowledge checks. A correct answer completes a lesson.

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

## Browser check

With Node.js, Playwright and its Chromium browser installed, run
`node academy.test.cjs` in this directory. Set `CHROME` to use a local Chromium
executable. The test opens local files and uses an isolated browser profile.

DM Sans is bundled under the [SIL Open Font License](font-license.txt).
