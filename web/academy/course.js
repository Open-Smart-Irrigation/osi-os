// A shared field reference, with a different problem and field task at each level.
const levels = ['Farmer', 'Technician', 'Professional'];
const groups = [
  'OSI essentials',
  'Installation & setup',
  'Irrigation basics',
  'Soil water',
  'Regenerative farming',
];
function scenario(task, question, choices, answer, reason, hint) {
  return { task, question, choices, answer, reason, hint };
}
const course = [
  {
    titles: ['Meet your OSI system', 'Trace a sensor reading', 'Design a monitoring network'],
    topic: 'How the OSI system works',
    group: 0,
    icon: 'radio',
    intro: 'Start at the last plant in a row. Can you trace its water back to the valve and its soil reading back to the probe?',
    minutes: 3,
    technician: [
      'Check the label on one probe and note how often it reports. Write down the time of its latest reading at the gateway.',
      'Switch your phone from farm Wi-Fi to mobile data. Try opening the local dashboard again.',
      'Reconnect to farm Wi-Fi and compare the latest reading time with your first note.',
    ],
    advisor: [
      'Draw the valve boundaries on a map of soil texture and slope. Mark every place where a single valve irrigates more than one soil unit, such as a sandy ridge and a clay hollow.',
      'Walk the candidate probe sites. Skip odd wet spots, like leaks or low hollows, and note which soil and crop stage each chosen spot stands for.',
      'List any part of the block where the crop could dry out unseen even while every chosen probe still reads wet.',
    ],
    steps: [
      'Walk one planted row from the supply pipe to the far end. Find the valve that starts and stops flow, then check a dripper beside a plant.',
      'Find the soil probe in that row. The sensor sends its readings by radio to a small computer on the farm called the gateway. Open OSI on your phone and match the reading to that spot.',
      'A zone groups the beds you water together with their probes and valves. Sketch which beds each valve feeds and mark where every probe sits.',
    ],
    detail:
      'OSI runs right on a Raspberry Pi gateway at the farm. Field sensors and valves talk to it over LoRaWAN radio, and your browser reaches it over the local network. When linked, the cloud keeps a mirror of the farm, while local readings keep arriving even if the internet drops.',
    work: [
      [
        'Follow the two links',
        'Start at the device label and match its ID to the dashboard. Have a second person watch the next scheduled report. If the local page opens but the sample time stays fixed, you have proved browser access only. Check the sensor side separately.',
      ],
      [
        'Map the blind spots',
        'Overlay valve boundaries on a soil map. Where one valve feeds two different soils, mark which side dries first and which side ponds first, and record how both react to the same run. More probes sharpen your picture, but they cannot give a shared valve two different run times.',
      ],
    ],
    cases: [
      scenario(
        'Follow the pipe down to the last plant, then point to the part that starts and stops water for the whole row.',
        'Which part turns the water on and off?',
        ['The probe', 'The valve', 'The phone screen'],
        1,
        'The valve controls flow. The probe only measures the soil where it sits.',
        'Trace the pipe back from a dripper. Which part physically opens and shuts the water?',
      ),
      scenario(
        'Sketch the LoRaWAN link and the local network link separately, and mark the gateway where they meet.',
        'Fresh readings keep showing up locally while the internet is down. Which link is working?',
        ['The radio link to the gateway', 'The cloud connection', 'The phone’s mobile data'],
        0,
        'A fresh reading on the local dashboard proves the sensor-to-gateway radio path works. Cloud sync can catch up later.',
        'Follow the signal from the probe to the Raspberry Pi. Does that path need the internet?',
      ),
      scenario(
        'A single block spans both sand and loam. Mark each soil unit and valve boundary, then sample both before deciding whether one schedule can cover them.',
        'Three probes all sit on the loam. What would improve coverage most?',
        ['Average all three probes', 'Make them report more often', 'Add a probe on a typical sandy spot'],
        2,
        'Three probes on loam still tell you nothing about how fast the sand is drying.',
        'Which soil type has no probe in it?',
      ),
    ],
  },
  {
    titles: ['Set up the gateway', 'Check the gateway on the bench', 'Plan a commissioning test'],
    topic: 'Gateway assembly and local access',
    group: 0,
    icon: 'box',
    intro: 'If the gateway can stay plugged into the farm router, only your phone needs Wi-Fi. Try opening the dashboard before you leave the bench.',
    minutes: 5,
    technician: [
      'Check the Pi board and radio module against the kit list. On a fresh image, complete the installer guide above before bench checks.',
      'With the antenna attached and power on, find the local IP address and confirm the OSI dashboard opens on the operator’s phone.',
      'Before creating zones, open Settings → Time zone as owner. Set Gateway time zone to the local region and city (for example Europe/Rome), select Save and check the confirmation. This default applies to new zones. Apply to all zones overwrites existing time zones, so use it only if that is your intention.',
      'Have the operator sign in on their own phone. After registering a sensor in the next lesson, verify a fresh reading on the bench first and again where the sensor will live.',
    ],
    advisor: [
      'Agree with the operator on the farthest block needing radio coverage and the longest acceptable gap between readings.',
      'After registering a sensor, watch it report near the gateway and again at the edge of that farthest block. Compare arrival times against its configured interval.',
      'Note every missed report and any part of the block you have not tested yet, then decide whether the results are strong enough for handover.',
    ],
    steps: [
      'These steps assume your installer has already set up the radio and secured the gateway. For a new kit, use the installer guide above. Check for the gateway, its matching radio antenna, an OSI memory card and the supplied power adapter. For a bare board, have the installer fit the radio and prepare the card first.',
      'With power off, seat the card in the Pi’s microSD slot and attach the antenna to the LoRa port. Keep the gateway dry. Connect it to your local router by Ethernet, then use the supplied power adapter.',
      'Join the farm’s main Wi-Fi on your phone. Use the dashboard address from your installer. If you don’t have it, open “Find the gateway from your phone” and choose what happened.',
      'Setting up a new farm without an account? On the gateway sign-in screen choose “No account? Register here”. Pick a username, enter and confirm a password, then choose Create Account. Sign in when the page returns. If the farm already has an account, ask the administrator how to access OSI. A standard gateway starts with one farm account. If each person needs a separate sign-in, ask the installer to turn that option on.',
    ],
    access: [
      [
        'The cable is connected but I can’t find the Pi',
        [
          'Leave the cable connected. Join the farm’s main Wi-Fi. Ask the owner to open the farm router’s app or the address on its label. You don’t need to open the Pi’s settings.',
          'Menu names vary. Try Connected devices, Clients, Attached devices or DHCP leases. Include wired devices. If the hotspot was OSI-OS-aabbcc, look for chirpstack-aabbcc. The last six characters usually match. If there is no name, check the wired MAC address for an ending like aa:bb:cc. Ask the installer if you are unsure.',
          'Use the IPv4 address on the Pi’s row marked online. In this example you would type http://192.168.1.43:1880/gui into the browser. Replace 192.168.1.43 with your number. The “Router” or “Gateway” address on your phone usually takes you to the farm router.',
        ],
        'clients',
      ],
      [
        'Where is the device list on my router?',
        [
          'Ask the owner to open the app they use to manage the router. If they use a browser, check the label on the router for its settings address. Menu names depend on the model.',
          'Huawei AI Life · Tap the router, then Connected devices. On some models open Devices first. In the web settings, look for Manage Device.',
          'TP-Link Deco M5 · Open the Deco app, tap Online Client, then tap the Pi to see IP Address.',
          'TP-Link TL-WR842ND v2 · In the router’s web settings open DHCP → DHCP Clients List. Look under Assigned IP. A lease can stay on the list after a device disconnects.',
          'Can’t open the router? Ask the owner, “Which IPv4 address does our OSI gateway have now?” Give them the last six characters of its hotspot name and say whether you used a cable.',
        ],
      ],
      [
        'I lost the hotspot while joining farm Wi-Fi',
        [
          'Leave the Pi powered and wait for any countdown to finish. If the OSI hotspot comes back, rejoin it. If it stays missing, join the main farm Wi-Fi. Ask the router owner whether the Pi appears under wireless devices.',
          'If the Pi is online, use its wireless IP address to open the dashboard. Its wired address can be different. If the Pi is missing or the page won’t open, use a cable to the trusted farm router and follow the wired steps above. Only connect a Pi whose Router Password has been set.',
          'If the password is still unset, or neither route works, ask the installer for help. Say whether the hotspot name disappeared or you can still join it but the page won’t load. Keep the original card. Rewriting it can erase farm records.',
        ],
      ],
      [
        'I’m on the hotspot and can open the Pi’s settings',
        [
          'Stay on OSI-OS-… even if your phone says “No internet”. Write down the last six characters. On this network the Pi’s settings are at http://192.168.0.1 and the OSI dashboard is at http://192.168.0.1:1880/gui.',
          'Before connecting to the farm network, set the Pi’s Router Password under System → Administration. The password protects the Pi’s settings. Leaving it blank won’t turn off the hotspot when the Pi restarts.',
          'Plug the network cable into a LAN port on the farm router. Only if the Pi’s setup page still responds, go to Network → Interfaces. Read IPv4 under LAN. For 192.168.1.43/24, copy only 192.168.1.43. Your address may differ. If the page stops responding, use the cable instructions above.',
          'Join the farm’s main Wi-Fi on your phone. Use the address you copied. A guest network may block access. If the Pi can stay on the cable, only your phone needs Wi-Fi.',
        ],
      ],
      [
        'The hotspot has never appeared',
        [
          'On a fresh OSI kit, leave the network cable out. Allow a few minutes for startup and check from a second phone nearby.',
          'Watch the Pi itself as it starts. Tell the installer the model, which lights stay on and whether the activity light ever flashes. Report lights on the radio board above the Pi separately. A steady light there cannot tell you whether the Pi finished starting.',
          'If neither phone sees the network, ask the installer to check the power supply and boot card. Keep the original card intact. A light alone cannot tell you the cause.',
        ],
      ],
      [
        'I have the Pi’s IP address',
        [
          'On the same network as the Pi, type the full address in your browser. For example, if the Pi is 192.168.1.43, open http://192.168.1.43:1880/gui. Replace the example number with yours.',
          'If you see OSI, bookmark the page. If you see the farm router, check the device list again. If the farm also uses 192.168.0.x, tell the installer the two networks may overlap.',
          'If yesterday’s address no longer works, look up the Pi in the router’s device list again. The router may have given it a new address. If the Pi is online but the page won’t load, check that your phone is on the main Wi-Fi. A guest network can keep devices apart.',
        ],
      ],
      [
        'Installer · Enable the radio in Concentratord',
        [
          'With the antenna attached, open the Pi’s settings. On its setup hotspot use http://192.168.0.1. On the farm network use the Pi’s current address without :1880/gui. Open ChirpStack → Concentratord and choose Slot 1 if shown.',
          'Under Global configuration tick Enabled. Choose SX1302 / SX1303 under Enabled chipset for the two SPI kits below. Choosing the chipset alone leaves a new radio off.',
          'Open the SX1302 / SX1303 tab. Match Shield model to the label on the module. Leave USB unticked for SPI. If the label says USB or you have another kit, stop and check its instructions.',
          'Set Channel-plan to the plan for this site and its sensors. Check the sub-band too if the plan has one. If you are unsure, confirm it with the supplier before you apply anything.',
          'Choose Save & Apply. Wait for the radio to start, refresh the page and check the footer for Gateway ID. A phone can hide the footer. Turn it sideways or use a screen wider than 600 pixels.',
        ],
        'radio',
      ],
      [
        'Installer · The radio has no ID or no readings',
        [
          'If the footer says “Could not read Gateway ID”, reopen Concentratord. Check that Enabled stayed ticked and that the chipset, Shield model and USB setting match the hardware. Disconnect power before checking the board fit.',
          'An ID means the gateway could read the radio. To test reception, register one sensor near the gateway, as shown in the next lesson. Note the time and wait for its next scheduled report.',
          'Check for a new reading with a later time. If none arrives, check the sensor is awake, its ID matches its label and its frequency plan matches the gateway. Record the last report time and any error for the installer before changing anything else.',
        ],
      ],
      [
        'Installer · The Pi needs to join farm Wi-Fi',
        [
          'If Ethernet can stay, leave it connected. If you must move the Pi to Wi-Fi, first set its Router Password and prove you can reach its settings by cable on the trusted farm network. Keep the cable in. A failed join can leave the setup hotspot unavailable.',
          'Using the wired address, open Network → Wireless on the Pi. Choose Scan and find the farm’s main network. Choose Join Network beside the matching name.',
          'Leave Replace wireless configuration unticked to keep the existing settings. Keep the suggested unused network name and note it down. Enter the farm’s WPA passphrase privately. Keeping the settings does not guarantee that the hotspot will stay visible.',
          'Check Create / Assign firewall-zone with the person who manages the network. The default wan zone may block local access to OSI even after Wi-Fi connects. If the correct zone is unclear, cancel and keep the cable.',
          'Choose Submit, then Save and Save & Apply. Wait for the countdown to finish. In Network → Interfaces find the new network by the name you noted. Read its IPv4 address, leaving off any slash and the digits after it.',
          'On the main farm Wi-Fi, open the dashboard at the wireless address. Once it opens, unplug Ethernet and try again in a fresh browser tab. If it fails, reconnect the cable and look up the wired address on the router. Keep both addresses labelled.',
        ],
      ],
    ],
    alternate: [
      'For a Pi 4B with a RAK2287 SPI module and its matching Pi HAT, use the rpi4 OSI factory image and check that the radio matches your local frequency plan. Flash the card using steps 2 and 3 below, then use these RAK steps in place of steps 4–6 and 9.',
      'With power unplugged, seat the RAK2287 in the HAT’s keyed mini PCIe socket and fasten it down. Line the HAT up across both rows of the Pi header. Snap the LoRa and GPS leads onto their marked sockets and attach both antennas before powering on, checking the fit against the RAK hardware diagram. Insert the flashed card, leave Ethernet unplugged, and connect the Pi supply last. Then continue with steps 7 and 8 below.',
      'In ChirpStack → Concentratord, open Slot 1 if shown. Under Global configuration tick Enabled and set Enabled chipset to SX1302 / SX1303. On that tab set Shield model to RAK - RAK2287. Leave USB off for SPI, pick your site’s Channel-plan, and keep the model defaults for this kit. Choose Save & Apply and finish the checks in steps 10 and 11. After registering a sensor, confirm a fresh report arrives.',
    ],
    setup: [
      'Check your parts first. These steps cover a Pi 4B with a Seeed WM1302 SPI radio. If you have a RAK2287 SPI kit, open the alternative guide above for the hardware and radio settings.',
      'For a new gateway, download the OSI factory image from OSI releases. Choose rpi5 for Pi 5 or rpi4 for Pi 4, 400, 3 or 2. Check the release notes for your kit.',
      'Flash the downloaded .img.gz onto a blank microSD card with Raspberry Pi Imager. Double-check the target drive before writing. Flashing erases the whole card, so keep any card with farm records well out of the way.',
      'This example uses a Raspberry Pi 4B, a Seeed WM1302 Pi HAT (adapter board), a WM1302 EU868 SPI module and a matching LoRa antenna at a European site. Check your labels. Other regions and USB modules need different settings.',
      'Unplug power. Slide the keyed radio module into the HAT socket and fasten its screws. Press the HAT straight down across both rows of the Pi’s 40 pins, checking that no row or end pin hangs off the side. Fit the supports so the boards stay apart.',
      'Align the antenna lead directly over the module’s round U.FL antenna connector and press straight down. Stop if it resists. Attach the matching aerial, support the lead and insert the flashed card. Connect the Pi 4 supply last. Leave Ethernet unplugged for setup.',
      'Join OSI-OS-… on your phone and write down the last six characters. They can help you find the Pi on the farm network. Before travelling, get the setup Wi-Fi password from the OSI README, Path A, step 4. Stay connected even if the phone reports no internet.',
      'Open http://192.168.0.1 while on that Wi-Fi and sign in to the Pi as root using the kit’s initial login instructions. On a fresh image with no password set, follow the prompt to set a private Router Password under System → Administration before connecting the gateway to the farm network.',
      'Open ChirpStack → Concentratord, then Slot 1 if shown. Under Global configuration tick Enabled. Under Enabled chipset choose SX1302 / SX1303. On its tab set Shield model to Seeed - WM1302, leave USB off for SPI, and choose the EU868 Channel-plan for this example. Match your local plan and device region before applying.',
      'Choose Save & Apply, wait for startup, and refresh the page. Look for a Gateway ID in the footer at the bottom. Narrow phone screens hide that footer, so turn the phone sideways or use a laptop with a view wider than 600 pixels. If the visible footer still reports an error, recheck Enabled, the shield model, SPI/USB setting, and channel plan, and disconnect power before inspecting the board fit. Once the Gateway ID appears, plug in Ethernet and check local access below.',
      'Join the farm’s main Wi-Fi. Ask the owner to find the Pi in the farm router’s wired device list. Under “Find the gateway from your phone”, use the cable example to match the name and open the dashboard. For a new farm, choose “No account? Register here”, enter a username and matching passwords, then Create Account. Sign in on return. The first account is the farm administrator. Public registration then closes. Keep the router login separate. Once wired access works, ask the installer to switch off the setup Wi-Fi if the farm no longer needs it.',
    ],
    detail:
      'Put the gateway on the trusted farm network. Guest Wi-Fi often blocks phones from reaching local devices. If the dashboard will not open, check power, the Ethernet cable, the gateway’s current address, and which Wi-Fi your phone joined. Mount the box dry and above splash height, keep the antenna clear of metal, and leave space around the Pi so it can cool.',
    work: [
      [
        'Test power, network, and radio in order',
        'Work outward from the box. Confirm the Pi powers up and finishes booting, check that the router lists it, and open the local page. Once you register a sensor, test it right next to the gateway first. Keep the same sensor and reporting interval when you take it out to the field.',
      ],
      [
        'Agree on pass marks before installing',
        'Agree on a record for each test site. Include the planned reporting interval, the times of several consecutive reports and a local operator’s initials. Repeat from the most distant site. One report near the gateway gives little evidence about service at the far end.',
      ],
    ],
    cases: [
      scenario(
        'Save the local dashboard as a bookmark, then show someone else how to open it on farm Wi-Fi.',
        'The hotspot was OSI-OS-01bc23. Which name should you look for on the farm router first?',
        ['chirpstack-01bc32', 'chirpstack-01bc23', 'Farm router'],
        1,
        'The last six characters match. Use the current address on that row after you confirm it is your Pi.',
        'Read the last three pairs in order. The first part of the name may change.',
      ),
      scenario(
        'Note the network name and the Pi’s address. Ask the operator to open the dashboard and sign in on their own phone.',
        'A wired laptop opens OSI fine, while a phone on guest Wi-Fi cannot. What do you check first?',
        ['A missing soil probe', 'The wrong sensor type', 'Network isolation on guest Wi-Fi'],
        2,
        'Guest networks usually block phones from reaching local devices. Switch the phone onto the trusted farm network.',
        'The gateway already answers the laptop. What is different about how the phone reaches it?',
      ),
      scenario(
        'Write a handover test for a farm with patchy internet that includes a local login plus a fresh field reading with its time and spot.',
        'Which result proves local monitoring still works when the internet is down?',
        ['A fresh time-stamped local reading', 'A saved screenshot of the dashboard', 'Yesterday’s cloud chart'],
        0,
        'Only a fresh local reading proves the field path is still live. Screenshots and old charts can hide a broken link.',
        'What on screen can only update if a probe sent new data right now?',
      ),
    ],
  },
  {
    titles: ['Add your first sensor', 'Register a LoRaWAN device', 'Verify device identity and units'],
    topic: 'Device registration and DevEUI',
    group: 1,
    icon: 'sensor',
    intro: 'Two sensors can look identical. Before you take them outside, label each one with the row where it will go.',
    minutes: 4,
    technician: [
      'Sign in as owner and open Add → Add device. Match Device Type to the hardware label before typing a location-based Device Name.',
      'Copy the 16-character DevEUI. When required, enter the matching 32-character AppKey privately on the gateway and select Add Device.',
      'Activate the sensor, then note which channel arrives, its unit, and the timestamp.',
      'After assigning a KIWI to a zone, open the gear on its device card. Enter the agreed whole minutes under Desired interval (minutes), such as 15, and choose Apply interval. The request stays pending until the sensor receives it, so check the spacing of several new reports before leaving.',
    ],
    advisor: [
      'Pick one probe in the ground and trace its physical tag all the way to the registered device and channel in OSI.',
      'Check the displayed units against the probe’s spec sheet. Set aside any data series whose sensor ID or depth you cannot confirm.',
      'Watch a known wetting event and check that the numbers move in the expected direction for that sensor type. Log any doubts before combining series.',
    ],
    steps: [
      'Sign in as the farm owner and choose Add → Add device. On an empty dashboard, tap Add Device. If your account only lets you view the farm, ask the owner to register the sensor.',
      'Choose the Device Type that matches the model on the box. Under Device Name, write a spot anyone can walk straight to, such as “East beans, row 4”. Copy the DevEUI, the 16-character ID made of digits and letters A to F.',
      'If your setup needs an AppKey, type the private 32-character key for that device into OSI only, then select Add Device. Wake up the sensor using its manual and wait for a fresh reading before leaving the bench.',
    ],
    detail:
      'On a KIWI with the magnetic switch from the v2 guide, hold the supplied magnet on the mark for five seconds, pull it away for at least three seconds, and allow up to ten minutes for the first join. Other models wake up differently. Seeing a device in your list does not prove reception. If nothing arrives after one normal interval, check the battery, wake-up step, model, and label with the installer. Keep private keys out of field notebooks and photos.',
    work: [
      [
        'Separate registration from radio reception',
        'If a device never reports, check its physical label against the chosen Device Type and DevEUI, and confirm the installer entered the right key and frequency region. If it worked on the bench and went quiet outside, retest it beside the gateway before changing settings.',
      ],
      [
        'Check the measurement chain',
        'For each field tag, write down the model, physical quantity, unit and first plausible change after wetting. Tension usually falls as the soil wets. Volumetric water content usually rises. If both rise at the same depth, check timing and channel identity before fitting a relationship.',
      ],
    ],
    cases: [
      scenario(
        'Write the spot name on the sensor tag and use that exact name on the dashboard.',
        'Two sensors look identical in the box. What tells you which one you are holding?',
        ['The crop name', 'The battery level', 'The DevEUI on the label'],
        2,
        'Every sensor has its own DevEUI. Match that label before you put a probe in the ground.',
        'Look for the unique code printed on the sensor itself that never changes when you move it.',
      ),
      scenario(
        'Match each hardware model to the catalog, including the generation on any STREGA valve, and log the first report time for every sensor.',
        'The new sensor shows up in the device list. What finishes your bench check?',
        ['A fresh, sensible reading', 'A new zone name', 'A photo of the box'],
        0,
        'Saving the form only creates a record. A fresh reading proves the radio link works and lets you check the value.',
        'Which proof can only appear after the sensor joined the radio network?',
      ),
      scenario(
        'Log model, channel, unit, and depth for every series, keeping SDI-12 volumetric water content (%) separate from tension (kPa).',
        'Two sensors both read 25, one in % and one in kPa. Can you pool those numbers?',
        ['Yes, the digits match', 'No, they measure different properties', 'Yes, if they sit at the same depth'],
        1,
        'Water content (%) tells you how much water is in the soil. Tension (kPa) tells you how tightly the soil holds onto it.',
        'Check what each unit measures before putting both numbers in the same column.',
      ),
    ],
  },
  {
    titles: ['Place a soil probe', 'Install and map probe depths', 'Choose representative root zones'],
    topic: 'Probe placement and soil contact',
    group: 1,
    icon: 'sprout',
    intro: 'After watering, where do you find both damp soil and fine roots? That’s a good place to start looking for a probe site.',
    minutes: 5,
    technician: [
      'Test radio reception at the installation spot and mark buried lines before digging. Prepare the probe according to its manual.',
      'Measure both the offset from the dripper and the depth below the surface. Match each cable to its input while you can still see it.',
      'Seat the probe firmly. Once you assign the KIWI to a zone in the next lesson, open the gear on its card, match SWT 1 depth (cm) and SWT 2 depth (cm) to your cable map, and leave unused channels blank. Choose Save sensor depths, then reopen to check.',
    ],
    advisor: [
      'Open a small inspection hole beside the row to see where active roots sit and where the wetted strip ends.',
      'Pick depths that sample active roots plus a deeper check near the bottom of the root zone, then repeat in a second typical spot.',
      'Review the depth plan as the crop enters a new growth stage. Note any period when a probe sat below active roots.',
    ],
    steps: [
      'After a normal watering, check beside a healthy plant to see how wide the damp soil spreads. Stay away from leaking drippers, wheel tracks and low hollows where water pools.',
      'Pick a spot among active roots inside that damp patch. Check that a fresh reading reaches the gateway from there before you dig, and watch for buried pipes or cables.',
      'Prepare and orient the probe as its manual shows. Seat the sensing tip firmly against soil with no air gaps, mark the spot clearly, and write down each channel’s depth below the surface in centimetres.',
    ],
    detail:
      'Before installing an IRROMETER WATERMARK probe, wet and dry the sensing tip two or three times in advance if possible, then soak it for at least five minutes right before it goes in. Mix local soil and water into a thin mud, coat the white sensor body, put mud at the bottom of the hole, seat the probe, and pack the same mud around it so no air gets trapped. Keep the radio dry. Other probes have their own prep steps. Where soil texture changes across the block, check each area separately, and keep the distance from the dripper consistent when comparing spots. If readings barely move through wetting and drying, check soil contact again.',
    work: [
      [
        'Keep a clear cable map',
        'Sketch the ground line and every cable before closing the hole, noting both depth and distance from the emitter. Two probes at the same depth behave differently if one sits outside the wetted strip. Take a photo of the layout before backfilling, keeping any labels that show private keys or passwords out of view.',
      ],
      [
        'Separate vertical and sideways movement',
        'To track water moving down, keep every depth at a similar distance from the emitter. To check sideways spread, hold depth steady and vary the offset from the emitter. Changing both at once makes a late response hard to read.',
      ],
    ],
    cases: [
      scenario(
        'Check the damp patch around a working dripper and find active roots inside it.',
        'Which spot best represents the row?',
        ['Beside typical roots in the damp patch', 'Under a leaking joint', 'On the dry footpath'],
        0,
        'A leak stays wetter than the row, while a footpath stays dry even when the crop has enough water.',
        'Picture checking the soil beside ten healthy plants. Which spot looks most like all ten?',
      ),
      scenario(
        'Sketch the cables and channel order before backfilling, then compare installed depths against the device settings in OSI.',
        'A probe sits loose inside a wide hole. What do you fix first?',
        ['Average a week of readings', 'Change the depth label', 'Reseat it for firm soil contact'],
        2,
        'An air gap cuts the sensing tip off from the soil it is supposed to measure.',
        'Can the sensor follow soil drying across a pocket of air?',
      ),
      scenario(
        'In an example 60 cm active root zone, 20 and 40 cm are reasonable starting depths. Verify root distribution in the field and adjust for crop stage.',
        'At emergence, roots only reach 25 cm deep. What is the limit of a 40 cm probe?',
        [
          'It measures all active roots',
          'It mostly shows soil below current roots',
          'It gives the surface evaporation rate',
        ],
        1,
        'Deep readings give background context, but you still need moisture checks where the young roots reach.',
        'Draw the 25 cm root tips and the 40 cm probe on the same depth scale.',
      ),
    ],
  },
  {
    titles: [
      'Create a watering zone',
      'Assign devices and configure a zone',
      'Audit area and efficiency',
    ],
    topic: 'Zones, assignment and configuration',
    group: 1,
    icon: 'map',
    intro: 'Which beds get water when you open this valve? Trace the pipe before you name the zone.',
    minutes: 4,
    technician: [
      'Open Add → Add zone and match the block name on the valve map, then select Create Irrigation Zone.',
      'Register any new STREGA valve via Add → Add device with its own DevEUI, key if required, and exact Valve generation. On the right zone card, link each registered unit via + Device → Assign existing → Assign Device.',
      'Open Configure. Check Timezone against the farm location and verify the units for area, flow, and efficiency. Save, reopen, and check every value against your field sheet.',
    ],
    advisor: [
      'Measure the irrigated area the valve waters, leaving out footpaths, headlands and neighbouring blocks.',
      'Compare your measurement with Configure → Area (m²) and find out where the Irrigation efficiency (%) figure came from.',
      'Recalculate a past watering run with the measured area, and report how much net depth shifts across realistic efficiency estimates.',
    ],
    steps: [
      'Trace one valve to the beds it waters. As owner, choose Add → Add zone, type a Zone Name such as “East beans”, and tap Create Irrigation Zone.',
      'For a new STREGA valve, register it first under Add → Add device. Match Device Type and Valve generation (Gen-1 or Gen-2) to its label, enter its name, DevEUI and any required key privately, and select Add Device. Check for recent contact before field use.',
      'On that zone card, choose + Device → Assign existing, pick your unassigned sensor, and select Assign Device. Repeat for the matching registered valve, then check both names against your field sketch.',
      'Open Configure on the zone card. Check Timezone with the installer, pick the crop and irrigation method, and check Area (m²) and Irrigation efficiency (%). Leave unmeasured values for a field check, and review the saved zone before setting any schedule.',
    ],
    detail:
      'Use New device only for equipment you have not registered yet. If a registered sensor is missing from Assign existing, check whether it already sits on another zone card, and confirm which beds depend on it before moving it. Where two beds share one pipe, OSI cannot water them separately.',
    work: [
      [
        'Check calibration units',
        'Run only this zone. Subtract the starting meter reading from the final reading. Multiply cubic metres by 1,000 to get litres, then divide by the elapsed minutes. For example, 0.8 m³ in 10 minutes gives 800 ÷ 10 = 80 L/min. Enter your measured rate under Irrigation calibration → Flow rate (L/min). Record the Measurement method. Reopen the zone and verify the saved values.',
      ],
      [
        'Report a range, not a false exact figure',
        'Between 75% and 85% efficiency, the same 12,000 L on 2,400 m² works out to 3.75–4.25 mm net. Note how you picked the efficiency value, and keep the raw meter volume alongside the estimate so another advisor can check the maths.',
      ],
    ],
    cases: [
      scenario(
        'Read the zone card out loud while pointing to the beds it should water.',
        'Your sensor is already registered and unassigned. Which tab puts it in East beans?',
        ['New device', 'Assign existing', 'Add zone'],
        1,
        'Assign existing attaches a device you already registered on the bench.',
        'You already registered the sensor earlier. Which tab links a device that is already in OSI?',
      ),
      scenario(
        'Check the zone card against the physical valve label, verify area in m², and enter measured zone flow in L/min under Irrigation calibration when available.',
        'A registered valve is missing from Assign existing. Where do you look first?',
        ['The rainfall chart', 'The crop calendar', 'Other zone cards'],
        2,
        'A device already attached to another zone will not appear as unassigned. Check the valve map before moving it.',
        'Assign existing only lists free devices. Where else on the dashboard could that valve be sitting?',
      ),
      scenario(
        'Net depth is litres × efficiency ÷ irrigated m². On 2,400 m², 12,000 L at 85% gives 4.25 mm.',
        'Someone enters the whole 4,000 m² parcel instead of the 2,400 m² irrigated area. What depth does the calculation give?',
        ['2.55 mm', '4.25 mm', '7.08 mm'],
        0,
        '12,000 × 0.85 ÷ 4,000 = 2.55 mm. Using the whole parcel understates depth by 40%.',
        'Keep the same 12,000 L and 0.85 efficiency, and divide by 4,000 m² instead of 2,400 m².',
      ),
    ],
  },
  {
    titles: [
      'Check your first readings',
      'Commission the field link',
      'Validate the first wetting cycle',
    ],
    topic: 'Data, history and missing readings',
    group: 1,
    icon: 'chart',
    intro: 'The chart looks the same as yesterday. Is the soil holding steady, or are you looking at an old reading? Check the time beside the number.',
    minutes: 4,
    technician: [
      'Open Data. Select the device and choose a range that includes a known watering event. Use Raw where available.',
      'Check the last report time against the expected interval. Mark missing samples, including any from the rain gauge.',
      'When two gauges serve the zone, open Configure → Rain gauge for this zone. Choose the representative gauge and save. OSI recalculates eligible days within the last 30 days. Totals recorded before OSI tracked rain coverage stay unchanged. Missing days stay blank. Record the change before comparing past totals.',
      'Confirm delivery at both ends of the line during the next planned run. Compare that observation with the event record.',
    ],
    advisor: [
      'Collect the operator’s start and stop times, time zone and irrigated beds, then line them up with the raw sensor series.',
      'Pin down the first response at each depth between two consecutive valid samples, and flag any window with missing readings.',
      'If the gap covers both changes, record the order as unknown. Use your field notes to narrow the time window.',
      'Check how much rain each tip represents. In MOD9 a Dragino LSN50 counts tips. At 0.2 mm per tip, 38 tips mean 7.6 mm. A 0.5 mm bucket would give 19 mm for the same count. Check and record the factor before using daily totals.',
    ],
    steps: [
      'Open Data and find your zone and sensor. On a history card, open the chart and pick a period covering the last watering. On desktop with Data analysis, choose the channel under Series and use Raw for individual samples.',
      'Check the most recent timestamp against the sensor’s normal reporting interval. Look for missing reports or a calibration warning. A blank rain record leaves rainfall unknown. If OSI asks you to choose between two gauges, pick the one covering this bed so one storm is not counted twice.',
      'Write down when watering started and stopped. Walk to the first and last drippers during a supervised run, then feel the soil by hand alongside the probe readings through one wetting and drying cycle.',
    ],
    detail:
      'During a timed STREGA run, watch in person that water starts in the right beds and stops when the timer finishes. Agree on a manual shutoff plan with the operator beforehand. A command record on screen never proves water reached a plant.',
    work: [
      [
        'Anchor the chart to a known run',
        'Ask the operator to note the exact start and stop of the next planned run and check that the zone clock matches their watch. Compare raw reports before and after. If timestamps advance while the value stays flat, check probe contact and sensor settings.',
      ],
      [
        'Tell a gap apart from a slow response',
        'Say the shallow probe reports at 08:00 and 08:15, and drops by 08:15. You know it reacted inside that 15-minute window. If the deeper probe missed its 08:15 report, you cannot tell from those samples alone which depth reacted first.',
      ],
    ],
    cases: [
      scenario(
        'Check when the last reading arrived and walk the row before trusting the number.',
        'The rain chart has a blank gap during last night’s storm. How much rain fell?',
        ['None', 'The same amount as yesterday', 'The chart cannot tell you'],
        2,
        'A gap means no reading arrived, not zero rain. Check a manual gauge or feel the soil.',
        'Can a silent rain gauge tell you whether it rained while it was offline?',
      ),
      scenario(
        'Compare report arrival times on the bench and in the field. If readings drop only after moving outside, check placement and radio coverage before redoing registration.',
        'What proves water reached the far end of a drip line?',
        ['The gateway accepted the command', 'Water came out of the last dripper', 'The zone card shows up'],
        1,
        'A closed supply or blocked pipe leaves plants dry even after OSI accepts the command.',
        'What could you still check at the last plant with your phone tucked away?',
      ),
      scenario(
        'Line raw samples up with the irrigation log, mark every gap, and check response timing across depths before summarising the day.',
        'A daily mean looks flat after a short irrigation run. What should you check next?',
        ['Inspect raw samples around the run', 'Call the valve broken', 'Fill gaps with zero'],
        0,
        'A 24-hour average easily hides a short wetting pulse. Pair raw timestamps with a physical flow check.',
        'Compare how long the watering lasted with how many hours one daily point averages together.',
      ),
    ],
  },
  {
    titles: ['Check water along a row', 'Measure flow and delivery', 'Estimate application depth'],
    topic: 'Drip uniformity, flow and depth',
    group: 2,
    icon: 'drop',
    intro: 'How much water does a plant at the far end of the row get in ten minutes? Compare it with a plant near the valve.',
    minutes: 3,
    technician: [
      'Pick emitters with the same rated flow at the head, middle and tail of several laterals across the block.',
      'Label each cup with the line and position. Measure each catch over the same period and repeat any unusual result at that outlet and its neighbours.',
      'Set that cup pattern beside the whole-zone meter reading. Log the flow rate in L/min along with the date and every outlet that was open.',
    ],
    advisor: [
      'Convert the target net depth into gross litres using the irrigated area and your estimated application efficiency.',
      'Divide gross litres by the measured whole-zone flow rate to get total run minutes.',
      'Compare that average against the lowest catch cups, and note whether poor uniformity or slow infiltration limits how much you can apply in one run.',
    ],
    steps: [
      'Set matching cups under drippers of the same rating near the start, middle and far end of the line. Catch water for the exact same time at each spot.',
      'Line up the cups in row order. If one looks low, repeat the test there and at the two nearest drippers. Mark any stretch that stays dry.',
      'To measure the whole zone, run that zone on its own. Read the water meter at the start and finish, then divide the litres used by the run minutes to get litres per minute.',
    ],
    detail:
      'One litre spread over one square metre is 1 mm of water. Divide total litres by irrigated m² for gross depth, then multiply by your estimated efficiency to get net depth. Remember that a zone average can still hide dry patches.',
    work: [
      [
        'Test more than one line',
        'Take equal-time catches from comparable emitters across laterals. Record each volume and its location. Several low catches along one lateral point to a different inspection than one low catch between two normal ones.',
      ],
      [
        'Check uniformity before prescribing minutes',
        'For eight equal-time catches of 60, 70, 90, 90, 95, 95, 100 and 100 mL, the low quarter averages 65 mL. The overall mean is 87.5 mL. Low-quarter distribution uniformity is about 74%. This small teaching sample illustrates the calculation. Use a field sampling protocol for an audit.',
      ],
    ],
    cases: [
      scenario(
        'Line the cups up in row order and compare the lowest one with the rest.',
        'The first cup holds twice as much water as the last cup. What should you do first?',
        ['Check the line and drippers', 'Double every run time', 'Move the last cup to the start'],
        0,
        'Watering longer gives the wet end more water too. Check for a blockage or pressure drop first.',
        'Think about the plants near the start of the row if you double the watering time.',
      ),
      scenario(
        'Read the zone meter before and after a steady ten-minute run, noting the date and which outlets were open.',
        'The meter rose by 800 L in 10 minutes. What zone flow rate do you record?',
        ['8 L/min', '80 L/min', '800 L/min'],
        1,
        '800 L ÷ 10 min = 80 L/min for the zone. A single dripper rate only describes one outlet.',
        'You want litres for one single minute, not the 10-minute total.',
      ),
      scenario(
        'For 6 mm net on 2,400 m² at 85% efficiency, gross volume is 6 × 2,400 ÷ 0.85 ≈ 16,941 L. Use measured zone flow, and check infiltration and runoff before scheduling.',
        'At a steady 80 L/min, how many minutes does that volume take?',
        ['90 minutes', '180 minutes', 'About 212 minutes'],
        2,
        '16,941 ÷ 80 ≈ 212 minutes. This is a volume estimate. Field conditions may call for split applications.',
        'Write the units beside each figure. Dividing litres by litres per minute leaves time.',
      ),
    ],
  },
  {
    titles: ['Read the root zone', 'Compare two tension channels', 'Interpret a tension profile'],
    topic: 'Soil water tension, kPa and pF',
    group: 3,
    icon: 'layers',
    intro: 'The top of a bed can look wet while deeper roots stay dry. Read two depths together to see where water actually went.',
    minutes: 4,
    technician: [
      'Verify the unit and installed depth for both channels first, then log the last valid reading and timestamp before watering starts.',
      'Spot the first drop in tension on each channel after watering, marking any missed reports that widen the timing window.',
      'Recheck on the next cycle. If the deeper probe keeps dropping before the shallow one, check cable labels, shallow probe contact, and water running down soil cracks.',
    ],
    advisor: [
      'Group records by location, depth, and unit, then mark which depths hold active roots at the crop’s current stage.',
      'Read each depth trace around a known watering run so you separate shallow wetting from water reaching the full root profile.',
      'When reporting pF, average comparable samples in kPa first and convert afterwards. Keep the raw kPa readings with their timestamps.',
    ],
    steps: [
      'Check the unit beside the reading first. Soil water tension in kilopascals (kPa) tells you how hard roots pull for water, so on the same probe a higher number usually means drier soil.',
      'Compare the same two probes before and after watering. If the shallow reading falls first, check again later to see whether the deeper one follows.',
      'Feel the soil beside the roots. Follow a few wetting and drying cycles with your advisor before you choose a number to guide watering.',
    ],
    detail:
      'Water content (%) and tension (kPa) measure different properties, and how they relate depends on the soil. OSI shows positive tension values, and converts positive kPa to pF with log₁₀(kPa) + 1. Keep calculations in kPa first.',
    work: [
      [
        'Check which depth responds first',
        'Mark the first drop in tension at each depth during the same event. Check reporting intervals and gaps. If the deep channel appears to respond first, verify the wiring map. Water may also follow a crack or the installation hole.',
      ],
      [
        'Read the profile, not one blended number',
        'Rising shallow tension over steady deep tension often means the top layer is drying while subsoil stays moist. Match each probe to active root depth, because averaging across depths can hide stress in a young crop.',
      ],
    ],
    cases: [
      scenario(
        'Compare yesterday’s and today’s readings on the same probe, then feel the soil beside it.',
        'Tension climbed from 18 to 35 kPa. What happened to the soil?',
        ['The soil got wetter', 'The soil got drier', 'Rain doubled'],
        1,
        'As soil dries, roots have to pull harder for water, so the kPa number climbs.',
        'Does a plant pull harder or less hard when the bed dries out?',
      ),
      scenario(
        'Match each channel to its installed depth and note when each one first drops after watering.',
        'The shallow probe drops first while the deep probe has not moved yet. What does that show?',
        ['Water reached the shallow layer', 'Water drained past all the roots', 'The deep sensor is broken'],
        0,
        'Deeper soil often wets later, or the run may not have reached that depth yet. Check later reports and soil contact before calling a fault.',
        'Stick to what has changed so far. What might show up an hour later?',
      ),
      scenario(
        'Keep depths separate. For two equally weighted samples on one channel, average them in kPa before converting to OSI’s logarithmic pF display.',
        'For 10 kPa and 100 kPa, what is the pF of the mean tension?',
        ['2.50', '3.00', 'About 2.74'],
        2,
        'The mean is 55 kPa, and log₁₀(55) + 1 ≈ 2.74. Averaging the displayed pF values (2 and 3) would wrongly give 2.50.',
        'Take the average in kPa first, then apply log₁₀(kPa) + 1.',
      ),
    ],
  },
  {
    titles: ['Try mulch on one bed', 'Track a soil cover trial', 'Design a paired cover trial'],
    topic: 'Regenerative farming and ground cover',
    group: 4,
    icon: 'leaf',
    intro: 'If you spread straw on a bean bed, will you gain an extra day before you need to water? Start with two beds that dry at much the same rate.',
    minutes: 3,
    technician: [
      'Choose two similar beds, check with timed catch cups that both get equal water, and mark the sensor spots.',
      'Log the date and area mulched, keeping probe depths and emitter offsets alike on both beds.',
      'Record both beds at the same hour after every run. Flag rain, weeding, leaks, or hardware changes that could skew the comparison.',
    ],
    advisor: [
      'Define the outcome first, then choose paired strips that share soil texture, crop stage, and exposure.',
      'Take baseline readings on both strips before mulching, randomly pick which side of each pair gets mulch, and log the water applied per square metre.',
      'Compare the change inside each pair, report the spread across pairs, and check whether one odd site is driving the result.',
    ],
    steps: [
      'Pick two neighbouring beds with the same crop, soil, and sun. Watch how both dry after watering before changing either one.',
      'Spread clean crop residue over one bed as mulch and keep the other under your usual practice. Give both the same depth of water and record any rain.',
      'Check both beds at the same depth and hour each day. Feel the soil, read the probes if fitted and look for signs of stress. Keep a paper record of the date and what you saw.',
    ],
    detail:
      'Dead residue shades the ground and slows evaporation. A living cover crop shades the soil too, but its roots still draw water. In a dry season, review when to end a living cover with a local advisor so the next crop is not left short.',
    work: [
      [
        'Keep the test easy to repeat',
        'Mark both spots clearly so anyone on the farm can find them. Check at the same hour in the same units, and flag leaks, cultivation, or a sudden change in canopy before comparing drying rates.',
      ],
      [
        'Pick your measure before starting',
        'With a fixed water input, compare the change in tension at matched depths over the same interval. To test water savings, hold crop condition steady and compare total millimetres applied instead, alongside yield and stress notes. A slower rise in kPa alone does not prove water was saved.',
      ],
    ],
    cases: [
      scenario(
        'Lift a corner of mulch to feel the soil, then check the bare bed at the exact same depth.',
        'Which pair gives mulch a fair test?',
        [
          'A shaded bed and a sunny bed',
          'This bed and last year’s crop',
          'Two similar beds watered equally',
        ],
        2,
        'When both beds start alike and get the same water, you can see what the mulch changed.',
        'Which two beds were most alike before you laid any mulch down?',
      ),
      scenario(
        'Match probe depths and emitter offsets, and log the start date, rain, and litres per square metre on both strips.',
        'The two strips have different areas and flow rates. What needs to match between them?',
        ['Water depth applied', 'Valve minutes', 'Total litres'],
        0,
        'Match litres per square metre (with similar delivery losses). Equal minutes or total litres put down different depths on different areas.',
        'Divide litres by each strip’s area so you compare how much water reaches every square metre.',
      ),
      scenario(
        'Use several paired strips across the field, randomly assign mulch inside each pair, take a baseline, and compare changes across multiple drying cycles.',
        'The mulched strip was already wetter before the trial began. How should you analyse the data?',
        [
          'Compare final readings only',
          'Compare changes from baseline inside each pair',
          'Drop the first week without checking it',
        ],
        1,
        'That head start was there before mulching. Compare the change within each pair and report spread across pairs before recommending a wider trial.',
        'Put Monday’s and Friday’s numbers side by side for both strips. What changed during the week?',
      ),
    ],
  },
  {
    titles: ['Watch water soak in', 'Run a paired ring test', 'Interpret infiltration rates'],
    topic: 'Infiltration and surface crusts',
    group: 4,
    icon: 'drop',
    minutes: 4,
    intro: 'Puddles linger in one bed after a shower. The bed next to it looks dry. Use the same amount of water to time how fast each surface takes it in.',
    steps: [
      'Pick a bare spot and a covered spot on similar soil, and feel both first to check whether one is already wetter.',
      'Use a ring that measures 15 cm across the inside. Push it about 7.5 cm into the soil. Leave the soil inside undisturbed and cover it with a thin plastic sheet.',
      'Pour 442 mL onto the sheet to make a 25 mm layer. Slide the sheet out gently. Time how long the water takes to soak in. Repeat straight away with the same amount. Compare the second times at several spots.',
    ],
    technician: [
      'Press a 15 cm inside-diameter ring 7.5 cm deep into spots with matching starting moisture. Stay clear of fresh footprints and note any surface crust.',
      'Pour 442 mL (25 mm) onto a plastic liner and slide it out gently. Let that first pour sink in, then time a second 25 mm pour. Discard any run where water leaks under the ring rim.',
      'Log the second soak time, the 25 mm depth, and the spot ID. Run several matched pairs before comparing covered ground against bare soil.',
    ],
    advisor: [
      'Pair spots by soil texture, slope, and starting moisture, recording recent wheel traffic and percent ground cover.',
      'For each timed pour, divide depth in mm by elapsed minutes and multiply by 60 for the average intake rate in mm/h.',
      'Compare rates inside each pair and check the spread across pairs. Watch for runoff during a real irrigation run before advising a faster application rate.',
    ],
    detail:
      'Infiltration measures how fast water gets past the surface, not how much stays near the roots. Water in a single ring also spreads sideways, and intake usually slows down as the soil wets.',
    work: [
      [
        'Inspect any slow spot',
        'Look closely at the soil surface after the water drains. A crust, a wheel track, or wetter starting soil can slow a spot down on its own, so repeat away from traffic before blaming the cover treatment.',
      ],
      [
        'Report the test depth and time',
        'A 25 mm pour that sinks in 15 minutes averages 100 mm/h over those fifteen minutes, while intake usually drops as a longer run wets the profile. Report test depth and duration alongside the rate.',
      ],
    ],
    cases: [
      scenario(
        'Walk the beds after watering and spot where water runs off into the footpath.',
        'One spot is already soaked before you start. How do you make the test fairer?',
        [
          'Pour extra water on the dry spot',
          'Pick two spots with similar starting moisture',
          'Only time the wet spot',
        ],
        1,
        'Starting moisture changes how quickly the next pour enters the soil, so pair spots that begin alike.',
        'Think about what happened at each spot before you started the timer.',
      ),
      scenario(
        'Write the spot ID on your timing sheet before starting the stopwatch.',
        'Water starts leaking out under the rim of the ring. What goes on your sheet?',
        ['A fast infiltration rate', 'Zero minutes', 'A failed test, then repeat nearby'],
        2,
        'Water sneaking under the rim drains the ring faster than the soil absorbed it.',
        'Your stopwatch counts every route water takes out of the ring, not only downward soak.',
      ),
      scenario(
        'Compare two 25 mm pours that soaked in over 15 minutes and 60 minutes.',
        'What were the average rates during those pours?',
        ['100 and 25 mm/h', '25 and 100 mm/h', '15 and 60 mm/h'],
        0,
        'Divide 1,500 by 15 or 60 to get 100 or 25 mm/h. Neither rate establishes a safe irrigation setting.',
        'Multiply 25 mm by 60 minutes per hour, then divide by each pour’s own time in minutes.',
      ),
    ],
  },
  {
    titles: [
      'Check a living cover before planting',
      'Track a cover crop through termination',
      'Plan the handover to the next crop',
    ],
    topic: 'Living cover and water for the next crop',
    group: 4,
    icon: 'sprout',
    minutes: 4,
    intro: 'You plan to sow next week. Pull back the green cover and feel the soil where the seed will sit.',
    steps: [
      'Write down the planting date and mark where the cover is still growing.',
      'Part the cover and feel the soil at seed depth and slightly deeper, then compare it with a nearby strip of similar soil where growth has already stopped.',
      'If the seedbed is drying fast and rain looks uncertain, talk with your local advisor about ending the cover sooner. Check seed depth again right before planting.',
    ],
    technician: [
      'Pick matched spots under live cover and under dead residue, checking that both probes report the same unit at the same depth.',
      'Record the last day of active growth and the date the cover was cut or terminated, then watch for regrowth.',
      'Track rain, irrigation, and probe readings right through planting. If fieldwork knocks or moves a probe, flag the date and record its new depth.',
    ],
    advisor: [
      'Estimate the seedbed moisture the next crop needs at emergence and the likely gap between ending the cover and sowing.',
      'Plan for two possibilities. If the forecast rain misses the field, when will you need to act? If it arrives, how deep must it soak to change that decision?',
      'Agree in advance on the field reading that brings termination forward. After sowing, log emergence and remaining ground cover to see how the trade-off played out.',
    ],
    detail:
      'A growing cover crop moves water out through its leaves (transpiration). Once growth stops, the surface residue still slows evaporation. When to end the cover depends on local weather, species, crop sequence, and available water.',
    work: [
      [
        'Spot a moved probe',
        'Cutting or tillage can pull a shallow probe closer to the surface. Check its depth before treating a sudden jump in tension as faster water use.',
      ],
      [
        'Compare two seasons with care',
        'Leaving a cover crop another week adds residue, but it also spends another week of soil water. Compare seed-zone moisture and emergence at the same planting stage, and note rainfall differences between years.',
      ],
    ],
    cases: [
      scenario(
        'Part the residue and feel the soil right at the depth where you plan to sow.',
        'Why check under a green cover even when the ground is shaded?',
        ['Shade always keeps soil wet', 'Living roots still draw water', 'Green leaves measure rainfall'],
        1,
        'Shade slows evaporation at the surface, while living roots keep pulling moisture out below.',
        'While the leaves block the sun, what are the living roots doing underground?',
      ),
      scenario(
        'Mark the day machinery passed near the sensor in the field log.',
        'A probe got nudged while cutting the cover crop. What do you check first?',
        ['Its depth and soil contact', 'The colour of the chart', 'Last year’s planting date'],
        0,
        'A shift of a few centimetres or a loose hole changes readings when moisture has barely moved.',
        'Could the sensing tip now sit in a different soil layer or next to an air gap?',
      ),
      scenario(
        'The next crop relies on rain and the shallow layer is drying faster than expected.',
        'Which finding best justifies ending the cover earlier than planned?',
        [
          'A higher residue target',
          'One wet reading below the seed zone',
          'Steady seed-zone drying with no reliable rain or irrigation ahead',
        ],
        2,
        'The next crop needs moisture right where its seed sits. Recheck the field and weigh extra cover growth against establishment risk.',
        'Focus on the thin layer where the next crop’s seeds have to germinate.',
      ),
    ],
  },
  {
    titles: ['Watch a valve open and stop', 'Commission a timed STREGA run', 'Audit first delivery'],
    topic: 'STREGA valves, timed openings and cancellation',
    group: 1,
    icon: 'clock',
    minutes: 5,
    intro: 'Ask someone to watch the far end of the row while you watch the valve. Before starting, agree who will shut off the supply if water goes to the wrong bed.',
    steps: [
      'Find the valve on your map and match its name on the zone card. Agree who will shut the manual supply valve if water hits the wrong bed or fails to stop. Postpone the test if nobody is ready to do that.',
      'Check that no other run is due soon. As owner, scroll below the zones to Valve control and choose Open on the STREGA valve. For a short supervised test, pick Custom, enter the agreed Duration (min), read the name and minutes aloud, and choose Open for that duration.',
      'Wait for the valve to pick up the request, watching the first dripper, the last dripper, and the neighbouring bed. If nothing starts, check valve contact and the water supply before asking for another run.',
      'The valve times its own close. Check the flow at the supply when the run ends. Water left in the line may drip for a while. If fresh water keeps flowing, use the agreed shutoff and call the installer.',
    ],
    technician: [
      'Match the STREGA label, generation, zone, and recent contact against the install sheet. Walk the line for leaks, confirm the operator can shut off the main supply, and keep clear of scheduled runs.',
      'As owner, scroll to Valve control below the zones (if missing, check the dashboard module and STREGA registration). On the valve card choose Open → Custom, set Duration (min) within 1 to 255 minutes using the shortest agreed time that still fills the line, note the starting meter reading, and confirm Open for the displayed duration once.',
      'Log the request time, valve report, and observed start of flow separately. Check both ends of the intended line. If the request stays pending, inspect last contact before retrying.',
      'Confirm that supply flow stopped when the timer ended and record the final meter reading. Shut off any unexpected flow and sort out discrepancies before building a schedule.',
    ],
    advisor: [
      'Agree on a test run long enough for the line to fill. Record the isolated block area, the meter units and any other outlets sharing that meter.',
      'Have the operator point out the valve and manual shutoff, then supervise a timed Open and compare the request time with actual flow.',
      'Check whether the meter change matches your measured flow rate times actual minutes, inspect distant emitters before accepting the zone average, and log any leak or flow after the timed close.',
    ],
    detail:
      'Cancel only pulls back a request still waiting to go out. It cannot close a valve that is already open. Whenever the result is uncertain, keep watching the line and assume the valve may still open.',
    work: [
      [
        'Water at the head, nothing at the tail',
        'If the meter turns and the first dripper runs while the far end stays dry, inspect the pipe and tail pressure. Sending another radio command waters the head twice without fixing the tail.',
      ],
      [
        'Check the meter against the flow rate',
        'At a steady 40 L/min, five minutes predicts 200 L. If the meter rises by 0.15 m³ (150 L), check the actual flow time, whether another outlet was open, and how flow was measured before using either figure for advice.',
      ],
    ],
    cases: [
      scenario(
        'Show your helper the manual shutoff. Agree on a signal to stop the test.',
        'Water keeps entering the wrong row. What comes first?',
        ['Wait for another report', 'Close the manual supply shutoff', 'Send the same request again'],
        1,
        'Stop the water physically first, then trace which valve feeds which zone before trying another test.',
        'Which step stops water on the spot, even if the radio link stays silent?',
      ),
      scenario(
        'Keep a record that separates radio delivery, valve status, and actual water movement.',
        'The valve reports open, but the water meter has not moved. What is proven?',
        ['The valve reported its state', 'The whole block got watered', 'The meter is faulty'],
        0,
        'Check the supply valve, meter, and pipe. A status report alone never proves water moved.',
        'Separate the radio message from what is happening inside the pipe.',
      ),
      scenario(
        'The isolated meter rose 0.18 m³ during a six-minute run on 300 m².',
        'What gross depth does the meter support?',
        ['6 mm', '0.48 mm', '0.6 mm'],
        2,
        '0.18 m³ is 180 L, and 180 L ÷ 300 m² = 0.6 mm gross. Estimating net depth still needs an efficiency value.',
        'Turn cubic metres into litres first (× 1,000), then divide by the 300 m² area.',
      ),
    ],
  },
  {
    titles: [
      'Does this bed need water today?',
      'Check the refill point',
      'Set and revise a refill rule',
    ],
    topic: 'When to irrigate, field capacity and refill points',
    group: 3,
    icon: 'sprout',
    minutes: 6,
    intro: 'A dry crust can hide damp soil. Check beside the roots before starting the pump.',
    steps: [
      'After a thorough soaking, let excess water drain away. Feel the soil by hand and write down the steady reading at root depth. That is your starting estimate of field capacity, the water soil holds after drainage.',
      'As the bed dries, compare fresh readings with how the soil feels around healthy roots. Agree a refill point with a local advisor for this crop and growth stage so you water before plants feel stress.',
      'Once readings hit that refill point, check a second spot, recent rain and the deeper probe. If the roots are dry and rain missed the bed, run your measured watering time. If rain soaked the roots, hold off and check again later today.',
      'After water has had time to spread, check both depths again. When only the top layer wets up, look for a blocked dripper or runoff. Note what you saw before changing the next run.',
    ],
    technician: [
      'Check that the channel reads soil water tension in kPa, then confirm its depth, calibration and latest timestamp. Check a second station in the same soil before acting on a jump.',
      'Record the drained reading after wetting. With the grower, compare several drying cycles against the agreed refill point, crop stage, and forecast, and check actual rain in the bed.',
      'As owner, check Settings → Modules → Trigger-based irrigation. If available, expand Trigger-based irrigation on the zone, pick Soil moisture SWT, and match Sensor to your cable map. If SWT 1 is at 20 cm and SWT 2 at 40 cm, choose Sensor 1 for a 20 cm decision depth.',
      'Under Threshold (kPa), pick Watering preference → Custom. For the 35 kPa example, enter it under Advanced threshold. On a real farm, use only locally agreed values. Review Duration (min) and Enabled with the operator before choosing Save schedule.',
      'For a manual run, use measured zone flow to deliver the planned depth, then check the next shallow and deep readings. If a decision would rely on an old sample, inspect the bed now and restore reporting.',
    ],
    advisor: [
      'Map active root depth and soil layers, and estimate field capacity for each layer after free drainage. Use a local tension-to-water-content relationship or measured water content to work out the deficit.',
      'Choose how much available water the crop can use before stress, adjusting for growth stage, expected demand, and the time needed to reach the last block.',
      'Track the deficit between readings. Add crop evapotranspiration (ET), the water lost through soil and leaves. Subtract rain retained in the root zone and net irrigation. Check against sensors after redistribution and investigate disagreement.',
      'Verify the refill rule over several cycles. Bring the next check forward in hot weather or with shallow roots, and revise the limit when the crop stage changes.',
    ],
    detail:
      'Suppose this bed’s refill point is 35 kPa. A rise from 25 to 36 kPa is a prompt to walk the bed and check. A reading of 36% is water content on a different scale. Never copy another bed’s number without checking the soil and crop.',
    work: [
      [
        'Know what OSI’s automatic check uses',
        'OSI checks once a day at 06:00 in the saved Gateway time zone (Settings → Time zone). Without a saved setting it uses the gateway’s own clock. The irrigation zone’s Timezone does not move this check. After a change, the next check still uses the old clock. At the first check on the new clock, OSI skips a zone if its last recorded trigger was less than 12 hours ago. Conditional irrigation uses its own check times. Neither system waters the instant a line crosses a threshold on the chart. OSI excludes readings linked to its WATERMARK integration from automatic decisions. Check the source in OSI before choosing a channel. The brand on the probe alone won’t tell you which integration supplied the reading.',
      ],
      [
        'Work out the deficit layer by layer',
        'In a uniform 300 mm root zone, 27% field capacity minus 23% current water content leaves a 12 mm deficit (0.04 × 300). With a 12% wilting point, available storage is 45 mm, so a locally chosen 30% depletion limit gives 13.5 mm. Add 4 mm of crop ET and subtract 1 mm of effective rain before the next turn and projected deficit reaches 15 mm. Plan for that turn and verify actual rain.',
      ],
    ],
    cases: [
      scenario(
        'Check two plants this morning and decide whether to inspect again at midday or start the planned run.',
        'Rain fell overnight. Both root spots feel damp and tension dropped well below the refill point. What now?',
        ['Double the watering time', 'Water by yesterday’s reading', 'Hold off and recheck later today'],
        2,
        'Both the soil check and the readings suggest the rain reached the roots. Check again as the day warms up.',
        'What soaked down to the roots since yesterday’s dry reading?',
      ),
      scenario(
        'A probe reports every 15 minutes, but its latest reading is three hours old and sits above the refill point.',
        'What should you do before relying on that reading?',
        ['Use it as current', 'Inspect the bed and trace the missing reports', 'Treat the gap as 0 kPa'],
        1,
        'Twelve missed reports leave three hours blind. Check the crop in person while tracing why reporting stopped.',
        'At one report every 15 minutes, how many readings never arrived in those three hours?',
      ),
      scenario(
        'A second block starts 8 mm below field capacity, loses 5 mm to crop ET, and keeps 2 mm of rain, with no irrigation.',
        'Where does it stand against a 10 mm refill limit?',
        ['1 mm past the limit', '3 mm below the limit', 'Exactly at the limit'],
        0,
        '8 + 5 − 2 = 11 mm, which is 1 mm past the 10 mm limit. Confirm it in the root zone before prescribing a run.',
        'Start with the 8 mm deficit, add water lost to ET, subtract rain kept, and compare with 10 mm.',
      ),
    ],
  },
  {
    titles: ['Set a watering time', 'Build and verify a valve schedule', 'Review a watering plan'],
    topic: 'Weekly schedules, one-time runs and conditional irrigation',
    group: 2,
    icon: 'clock',
    minutes: 5,
    intro: 'Only schedule a valve you have already watched open and stop. Then pick a weekly repeat or a single extra run.',
    steps: [
      'Under Valve control below the zones, find the right STREGA valve and open Schedule. Check the farm clock and any watering already booked for that day.',
      'For a repeat, tap + Weekly, choose Days, Start, and Duration (min), and read the end time aloud. Leave space between runs and stay within four windows per day.',
      'For one extra run, select + One-time and set Date, Time and Duration (min). Keep the gateway online. It can send the command up to 10 minutes late, though the request may expire sooner. Check its status before scheduling another run.',
      'Check the preview and choose Save. For weekly runs, check Compiled week and wait for valve confirmation. Watch the first run, and review the plan after rain or a change of crop.',
    ],
    technician: [
      'Check Configure → Timezone on the zone and confirm the valve clock matches farm time. Open Schedule under Valve control, inspect Compiled week, and map any other valves sharing the pump.',
      'Choose + Weekly and set Days, Start, and Duration (min), leaving rest time for the line and pump. Check all selected days for overlaps and the four-window daily limit, then select Save.',
      'Wait for confirmation and inspect the compiled windows. A saved plan can still be waiting for the valve. If unconfirmed, check contact and reconcile the plan before making another edit.',
      'For a single exception, use + One-time with Date, Time, and Duration (min). Confirm gateway availability at dispatch, watch the run, and recheck the field after any change.',
    ],
    advisor: [
      'Convert the net target into gross litres and minutes from zone area, efficiency, and measured flow, and check how much the soil can take before ponding.',
      'Review each valve’s Compiled week with the operator. Add up flow demand during overlaps and compare it with available pump flow, splitting or staggering runs within the four-window daily limit.',
      'For each weekly change, specify when to review soil tension, rain, and crop stage. Verify delivery on the first run before counting that plan in a water balance.',
    ],
    detail:
      'Once a valve confirms a weekly plan, it stores those windows locally and can keep watering through an outage. A one-time opening relies on the gateway to send it. Check for a pending run before adding a replacement.',
    work: [
      [
        'When conditional irrigation makes sense',
        'On a qualified gateway, Configure conditional irrigation lets you choose a condition, source, check times, duration and valves. Verify the policy timezone, source and limits. Review the conversion before saving. Switching clears the fixed valve program. Check the update and Next check. Pausing does not restore the old program.',
      ],
      [
        'Check why a run was skipped',
        'Compare Last check with the planned time, source freshness, and field observations. A dry reading between checks does not trigger an immediate run. Confirm delivered water separately before crediting any irrigation.',
      ],
    ],
    cases: [
      scenario(
        'A fresh transplant bed needs water tomorrow only. Show the owner how to run it once without repeating next week.',
        'What sends a one-time opening request to the valve?',
        ['The gateway', 'Your phone screen', 'A second weekly plan'],
        0,
        'The gateway sends the request. Leave it running and check the bed when the run is due.',
        'Once you lock your phone, which device waits for the scheduled minute and radios the valve?',
      ),
      scenario(
        'Tuesday already has four separate weekly windows, and a new crop needs a fifth turn.',
        'What fits the valve’s weekly plan?',
        ['Save all five windows', 'Rework demand to fit inside four windows', 'Overlap two windows'],
        1,
        'A STREGA weekly plan holds at most four windows per day. Keep runs separate, check Compiled week, and wait for confirmation.',
        'Count how many separate windows that valve would need on Tuesday against its daily limit.',
      ),
      scenario(
        'Two valves would each pull 45 L/min from a 70 L/min pump during the same half hour.',
        'What change protects your measured application rates?',
        ['Assume equal delivery', 'Raise the estimated efficiency', 'Stagger the runs and recheck flow'],
        2,
        'Running together, the valves demand 90 L/min from a 70 L/min pump. Stagger them and confirm flow under the new setup.',
        'Add both simultaneous flows together and compare that total with what the pump can supply.',
      ),
    ],
  },
  {
    titles: [
      'Why did the readings stop?',
      'Trace a missing sensor report',
      'Decide what to do with a gap in the record',
    ],
    topic: 'When a working sensor stops reporting',
    group: 1,
    icon: 'radio',
    intro: 'The beans have a fresh reading. The tomatoes still show yesterday’s figure. What would you check before walking out to the plot?',
    minutes: 5,
    technician: [
      'In Data, compare the last report times on the same gateway. Select Raw where available. If times keep advancing but the value stays the same, check the soil and probe contact before assuming a radio fault.',
      'Inspect the battery indicator if fitted, antenna, enclosure and probe leads. Ask what changed in the row just before reports stopped.',
      'Keep the device registered. If the transmitter can be moved without disturbing the buried probe, test it near the gateway. Allow a full reporting interval. Repeat in the row.',
      'Record the results in both locations. For a fixed installation, follow the manufacturer’s signal test procedure or ask the installer for a site check.',
    ],
    advisor: [
      'Mark the last valid report and the first fresh one after the gap. Check whether the gap covers a shower or an irrigation run.',
      'Walk the affected beds. Use soil checks at root depth to guide the next decision. A nearby sensor can help you compare conditions if its soil and watering history match.',
      'Leave missing values blank. If a gap spans the first response to irrigation, report the interval in which wetting may have occurred.',
    ],
    steps: [
      'Open the local dashboard. Check when the sensor last reported and how often it normally sends a reading. Compare it with another sensor on the same gateway.',
      'If every sensor is overdue, check the gateway has power and the local dashboard opens. If only one is late, walk to that row.',
      'Look for a cut cable, a damaged case or something new in the way of the signal, such as a parked trailer. Leave the sensor registered in OSI.',
      'Until fresh readings return, check the soil beside two healthy plants by hand before deciding to water, and pass your written notes to the installer.',
    ],
    detail: 'Keep the last reading and its time together. A reading of 35 kPa taken before last night’s rain describes yesterday’s soil.',
    work: [
      [
        'What to send the installer',
        'Include the device name and model, the last report time, the usual interval, whether other sensors are reporting and the results of your field check. Keep keys and passwords private.',
      ],
      [
        'What can you still conclude?',
        'A probe reads 40 kPa at 10:00 and 24 kPa at 13:00. The intervening readings are missing. You can report a fall in tension during those three hours. The gap leaves the timing uncertain.',
      ],
    ],
    cases: [
      scenario(
        'East tomatoes last reported at 09:15. West beans reported at 09:45. Both usually report every 15 minutes.',
        'What should you check first when only one sensor goes quiet?',
        [
          'Delete and register it again',
          'Inspect the sensor, cable and nearby obstacles',
          'Restart the farm router',
        ],
        1,
        'The other sensor still reaches the gateway. Check the quiet sensor and its surroundings first.',
        'Which part of the system do the tomatoes and beans share, and which part belongs to just one row?',
      ),
      scenario(
        'A probe that went silent inside a tall, irrigated maize row reports right on schedule as soon as you test it beside the gateway.',
        'Which test would help you check the radio path?',
        [
          'Compare several reports in each location',
          'Register the device under a different name',
          'Change the probe depth',
        ],
        0,
        'Repeated failures in the row and reliable reports nearby suggest a coverage problem. A single successful report can miss an intermittent fault.',
        'Keep the device and its settings the same. Which condition changed when the reports resumed?',
      ),
      scenario(
        'Review a missed stretch of data that includes a planned watering.',
        'At 08:00 the probe read 38 kPa. The next valid reading was 21 kPa at 11:00. Which statement can you defend?',
        [
          'The soil began to wet at 09:00',
          'The valve delivered the full plan',
          'Tension fell between the two readings',
        ],
        2,
        'The two readings show the change. The gap hides its timing, and neither reading measures the litres delivered.',
        'Which part of the story can you read directly from the two samples?',
      ),
    ],
    example: [
      'Two sensors on the same gateway normally report every 15 minutes. At 09:35 the last report from the onion bed is still 08:45. The bean bed reported at 09:30. Where would you start?',
      'Compare the two clocks',
      'Start at the onion bed. The gateway heard the other sensor five minutes ago. Check the onion sensor’s label and power, then try it closer to the gateway if you can do so without disturbing the probe. Leave the working sensor in place for comparison.',
    ],
  },
  {
    titles: [
      'Why is one end of the drip line dry?',
      'Diagnose clogs, pressure drops and leaks',
      'Compare flow, pressure and slope',
    ],
    topic: 'Dry rows, blocked drippers and leaks',
    group: 2,
    icon: 'drop',
    intro: 'The first plants look fine. At the far end, leaves are drooping. Before adding minutes to the run, compare a few drippers along the row. You may also hear them called emitters.',
    minutes: 5,
    technician: [
      'With the same outlets running, compare today’s zone flow with the rate measured when the system worked well.',
      'Label cups by row and position. Compare several lines. A sharp fall after one spot calls for a check there. A gradual fall across several rows calls for pressure checks.',
      'Compare pressure at the start and end of each line with the equipment specifications. Check the supply, filter and valve if several rows are affected.',
      'Follow the manufacturer’s maintenance procedure. After servicing, repeat the catches and meter check with the same outlets open.',
    ],
    advisor: [
      'Sketch the low catches on a map. Mark slope, changes of pipe size and which rows share a filter or valve.',
      'Compare rows of similar length and elevation. Check whether the pattern follows the slope or starts at a particular fitting.',
      'Use the meter and pressure readings to choose the next inspection. Review run times only after the delivery problem has been fixed and the catches repeated.',
    ],
    steps: [
      'During a planned run, walk the line. Look for a wet patch beside a split pipe, a kink or water running from the end of the line.',
      'Catch water for the same time under matching drippers near the start, middle and end. If one cup is nearly empty, try the drippers on either side.',
      'One low catch between two normal ones suggests trouble at that dripper. If catches get smaller along the row, try the next row too. Mark where the change starts.',
      'Show the pattern to the installer. After any repair, repeat the test in the same places.',
    ],
    detail: 'Before opening a filter or fitting, shut off the supply and have a trained operator release the pressure and verify it is safe to open. Follow the equipment manual.',
    work: [
      [
        'Read the catches in order',
        'Five cups collect 95, 90, 20, 95 and 90 mL. Start at the third dripper. On another line the cups collect 100, 80, 65, 50 and 40 mL. Check pressure along that line and compare it with the next row.',
      ],
      [
        'Which way did the meter move?',
        'The zone usually takes 80 L/min. If flow falls to 62 L/min and several rows are weak, check for a restriction in the shared supply. If flow rises to 96 L/min while one row goes dry halfway along, look for water escaping upstream of the dry stretch. Confirm either explanation in the field.',
      ],
    ],
    cases: [
      scenario(
        'Label five cups in row order and compare the catch at each position.',
        'Four cups hold about 95 mL each, while the middle cup holds 20 mL between two normal neighbours. What is the likeliest fault?',
        [
          'The pump is too small for the zone',
          'That single dripper is blocked or pinched',
          'The whole block needs twice the run time',
        ],
        1,
        'The neighbouring drippers still deliver about the same amount. Repeat the catch at the weak spot before asking for a repair.',
        'How do the cups on either side of the weak dripper compare?',
      ),
      scenario(
        'Compare today’s zone flow and cup volumes with the last test that used the same outlets.',
        'Row 2 drops sharply past the midpoint and its tail holds 35 mL, while zone flow jumps from 80 to 96 L/min. What should you look for first?',
        [
          'A clogged main filter reducing supply',
          'A higher threshold on the soil probe',
          'A leak, split pipe or blown fitting upstream of the dry stretch',
        ],
        2,
        'More water is entering the zone while less reaches the end of that row. Check for a leak or a loose fitting before changing pressure.',
        'Ask yourself where the extra 16 L/min on the zone meter is going if the far end of Row 2 is dry.',
      ),
      scenario(
        'Map the catch volumes on a slope. Look for a pattern that several lines share.',
        'On every row the catch falls from 100 mL to 55 mL. Zone flow has fallen from 80 to 62 L/min. What would you check first?',
        [
          'Shared supply, filter and pressure readings',
          'One dripper at the end of the first row',
          'The soil probe calibration',
        ],
        0,
        'Several rows changed together. Check the supply they share and compare pressure at both ends before deciding on a repair.',
        'Notice that total zone flow dropped as every tail faded. Which upstream part can restrict the whole block?',
      ),
    ],
    example: [
      'Three cups on one line catch 200, 45 and 195 mL in the same time. The smallest catch comes from the middle. Would you extend the run?',
      'Read the pattern in the cups',
      'First repeat the catch with a different cup under the middle dripper. Check that the water actually lands in it. If the two neighbours still deliver much more, inspect that outlet. A longer run gives both neighbours extra water too.',
    ],
  },
  {
    titles: [
      'Do I still need to irrigate after rain?',
      'Check two probe depths after rain',
      'Estimate effective rainfall for a plot',
    ],
    topic: 'Rain on tomato beds and water at root depth',
    group: 3,
    icon: 'layers',
    intro: 'The rain gauge caught 15 mm overnight. Water ran along the path between the tomatoes. How much reached the roots?',
    minutes: 5,
    technician: [
      'Open Data and check the rain gauge and the two tension channels over the same hours. Use Raw where available. A gap in the rain record leaves the total uncertain.',
      'Match the channels to their installed depths. Check the times of the last reports before the shower and the first reports after it.',
      'Walk the bed. Look under the mulch and along the furrow. Note where water pooled or ran off.',
      'Check both probes again after drainage. Write down when each one first responded and any gaps in the readings.',
    ],
    advisor: [
      'Estimate the water needed to bring the active root zone back to field capacity before the rain. Record root depth, soil layers and crop stage.',
      'Estimate how much rain entered the soil. Consider the slope, surface crust, mulch and where water collected. Try more than one estimate if runoff is uncertain.',
      'For a short storm with negligible crop use, limit the refill credit to the space available in the root zone. Record any remaining deficit separately from the amount you plan to apply.',
      'Compare the estimate with field observations after drainage. A tension reading can tell you the direction of change. Converting it to millimetres requires a local soil water retention curve and the depth each reading represents.',
    ],
    steps: [
      'Walk the tomato beds. Look for streaks of washed soil and water at the lower end of the rows. Check where rain ran off any plastic mulch.',
      'Part the mulch beside two plants. Feel the soil near the surface and again among the deeper roots. On this plot the grower checks at 15 and 35 cm. Use the depths where your own crop has roots.',
      'Compare fresh readings from both depths with the readings before the rain. If only the shallow probe has responded, allow time for the water to move and check again.',
      'If both depths are damp and tension is well below the agreed refill point, hold off and set a time to recheck. If the soil is still dry, review the next run with the grower.',
    ],
    detail: 'Effective rainfall is the part of the rain that stays within reach of the roots. A gauge measures what fell at its location. Some water can run off the bed or drain below the roots.',
    work: [
      [
        'Which depth has responded?',
        'After 18 mm of rain, tension at 15 cm falls from 42 to 24 kPa. At 35 cm the reading stays near 46 kPa. Check the times on both channels. With fresh readings, you have evidence of shallow wetting. The deeper response may come later.',
      ],
      [
        'How much room is left for rain?',
        'A 400 mm root zone starts 16 mm below field capacity. Of a 20 mm shower, suppose 10 mm stays in the root zone. The remaining deficit is 6 mm. If 17 mm enters instead, only 16 mm can refill that deficit after drainage. With negligible crop use and no other flows, the extra 1 mm drains deeper.',
      ],
    ],
    cases: [
      scenario(
        'After a sharp afternoon shower on the tomato plot, part the mulch beside two plants and feel the soil shallow and deep.',
        'After rain, you see muddy streaks in the furrow. The soil at 35 cm still feels dry. What can you conclude?',
        [
          'Skip irrigation for a week',
          'Some water ran off and the deeper roots may still need water',
          'The rain gauge must be broken',
        ],
        1,
        'The soil check tells you the deeper layer is still dry at that spot. Check a second plant and allow time for water to move before changing the run.',
        'Compare the water that ran down the furrow with how the soil felt at 35 cm.',
      ),
      scenario(
        'In Data, line up the storm’s rain timestamps with the 15 cm and 35 cm tension channels on the tomato bed, then walk the mulched ridge.',
        'Two hours after an 18 mm shower, the 15 cm probe dropped from 42 to 24 kPa while the 35 cm probe stayed at 46 kPa with fresh timestamps. What is the likeliest picture?',
        [
          'So far, only the shallow probe shows wetting',
          'The 35 cm probe lost radio signal',
          'The full root zone is back at field capacity',
        ],
        0,
        'Both sensors have reported. The shallow reading has changed. Recheck later to see whether water reaches the deeper roots.',
        'Which reading changed between the two checks?',
      ),
      scenario(
        'Estimate how much water is still missing from a 400 mm root zone after a storm.',
        'The soil starts 16 mm below field capacity. The gauge catches 20 mm. Assume half stays available to the crop and crop use is negligible. What deficit remains?',
        ['0 mm, because 20 mm is larger than 16 mm', '6 mm', '10 mm'],
        1,
        'Half the rain adds 10 mm to the root zone. Subtract 10 from 16 to get 6 mm. The assumed half is just for this example.',
        'Take 50% of the 20 mm gauge total first, then subtract that effective rain from 16 mm.',
      ),
    ],
    example: [
      'A rain gauge beside the tomatoes caught 12 mm. You saw water run down the path. Can you cross 12 mm off today’s irrigation plan?',
      'Follow the water below the surface',
      'The gauge tells you what fell at one spot. Check the soil beneath the mulch and again near the lower roots after the water has had time to move. Compare the readings with those before the shower. You still need a local estimate of effective rainfall to put a number on the water the crop gained.',
    ],
  },
  {
    titles: ['How much soil is still covered?', 'Measure crop residue along a line', 'Compare ground cover across a field'],
    topic: 'Measuring crop residue after planting',
    group: 4,
    icon: 'leaf',
    intro: 'The planter has pushed maize stalks into strips. From the gate the field looks covered. How much bare soil lies between the strips?',
    minutes: 4,
    steps: [
      'Take a marked cord and a notebook. For a short practice count, tie ten knots the same distance apart.',
      'Lay the cord across the rows at an angle. Leave the stalks where they fell. Stand over each knot and look straight down at its left edge.',
      'Make one mark on your paper if a piece of dead crop stalk or leaf lies under that edge. If it falls on bare ground, leave it out. Two leaves at one knot still count once.',
      'Try another part of the field. Keep both counts so you can show someone where the gaps are.',
    ],
    technician: [
      'After planting, mark a 15 m tape at 15 cm intervals. Start at 15 cm and finish at 15 m to get 100 points.',
      'Stretch the tape at about 45 degrees to the rows. This counting line is called a transect. Keep the tape close to the ground without dragging the residue.',
      'Look straight down at the same edge of each mark. Count each point once if it falls on dead crop residue. Record living cover separately.',
      'Repeat in several places. Note the date, field operation and position of each line so the next person can repeat the count.',
    ],
    advisor: [
      'Walk the field before choosing lines. Treat headlands where machinery turns separately from the cropped interior if the surfaces differ.',
      'Place several lines in each area without choosing the most striking gaps. Keep the number of points and the counting rule the same.',
      'Report the spread of results in each area. If the grower needs one field estimate, weight the area means by their share of the field.',
      'After the next rain, revisit the exposed patches. Note signs of crusting or runoff and compare them with nearby covered ground on a similar slope.',
    ],
    detail: 'Stalks and leaves soften the impact of rain. Your count estimates how much soil they cover. To find out whether the crop has more water, check moisture around the roots as well.',
    work: [
      ['Make two counts comparable', 'Have two people count the same line separately. If their totals differ, revisit the marks they judged differently before moving the tape.'],
      ['Keep a small bare patch visible in the results', 'A bare headland can disappear in a field average. Keep its own count alongside the overall figure, especially where water runs off the field.'],
    ],
    example: [
      'Along one cord you count seven covered knots out of ten. Along another you count three. Would it help to show the grower only the average?',
      'Look at the two lines separately',
      'Together the counts give 10 covered points out of 20. That 50% hides a difference between the two spots. Mark the barer patch on a sketch and go back after the next shower to see where the soil has crusted.',
    ],
    cases: [
      scenario(
        'Show a neighbour how you decide whether a knot counts.',
        'Two dry maize leaves overlap under one knot. How many marks do you make?',
        ['None', 'One', 'Two'],
        1,
        'That knot checks one spot on the ground. A second leaf covers the same spot.',
        'Imagine a third leaf landing on the same pile. Has the patch spread any wider?',
      ),
      scenario(
        'Compare two counts of the same line and settle any differences in how you scored the marks.',
        'You find residue at 63 of 100 marks. What can you report?',
        ['63% cover along this line', '63% less evaporation', '63% cover across the whole farm'],
        0,
        'You sampled 100 points on one line. Repeat the count elsewhere before describing the field.',
        'Which part of the farm did your tape actually cross?',
      ),
      scenario(
        'Use the area of each part of a field to estimate overall cover.',
        'The headland covers 1 ha and averages 20% residue cover. The other 3 ha average 60%. What is the estimate for all 4 ha?',
        ['40%', '60%', '50%'],
        2,
        'The two areas contribute 0.2 ha and 1.8 ha of cover. Together that makes 2 ha out of 4, or 50%.',
        'Convert each percentage into hectares of covered ground before adding the two areas.',
      ),
    ],
  },
];

// Append lessons. Their indexes identify bookmarks, progress, related topics, sources and practice tools. Reorder only the path below.
const ids = [0, 1, 2, 3, 4, 11, 5, 14, 6, 15, 7, 12, 16, 13, 8, 17, 9, 10];
const related = [
  [1, 4],
  [2, 5],
  [1, 4],
  [7, 9],
  [2, 11],
  [14, 7],
  [15, 13],
  [3, 12],
  [17, 10],
  [6, 8],
  [8, 12],
  [4, 13],
  [7, 16],
  [11, 12],
  [2, 5],
  [6, 11],
  [12, 9],
  [8, 9],
];
const glossary = [
  ['Reporting interval', 'How long a sensor normally waits between messages. Check its own settings before deciding a report is late.', 14],
  ['Emitter', 'The outlet on a drip line that delivers water to the plant. Also called a dripper.', 15],
  ['Effective rainfall', 'The part of a shower that stays in the root zone and is available to the crop.', 16],
  ['Crop residue', 'Stems, leaves and other plant material left on the ground after harvest.', 17],
  ['Transect', 'A line across a field where you make observations at regular intervals.', 17],
  ['AppKey', 'Private key used when a device joins the radio network. Keep it out of shared notes and photos.', 2],
  ['DevEUI', 'A 16-character device ID printed on the label. Match it before assigning a device.', 2],
  ['LoRaWAN', 'The long-range radio network linking field sensors and valves to the gateway.', 0],
  ['Concentrator', 'The radio board inside the gateway that listens on several channels at once.', 1],
  ['Uplink', 'A radio message sent from a field device back to the gateway.', 5],
  ['Zone', 'Beds you water together, grouped with their sensors and valves.', 4],
  [
    'SWT · kPa',
    'Soil water tension in kilopascals. On OSI, a higher number means the soil holds water more tightly.',
    7,
  ],
  ['VWC · %', 'Volumetric water content. At 20%, one litre of soil holds about 200 mL of water.', 7],
  ['pF', 'A log scale for soil tension. OSI shows 10 kPa as pF 2 and 100 kPa as pF 3.', 7],
  ['Field capacity', 'The water left in soil once excess water drains away.', 12],
  [
    'Refill point',
    'The locally chosen point at which you plan to replace water used from the root zone.',
    12,
  ],
  ['ET', 'Evapotranspiration combines water lost by evaporation with water released by plants.', 12],
  [
    'Net depth',
    'Water reaching the crop’s root zone for its intended use, given as millimetres over the irrigated area.',
    6,
  ],
  ['Infiltration', 'How fast water soaks into the soil surface. Compare rates over the same test depth.', 9],
  ['Mulch', 'Material laid on top of the soil to shade and protect the surface.', 8],
  ['Cover crop', 'A crop grown to protect or build soil. While alive, its roots also draw water.', 10],
  [
    'Pending opening',
    'The request may still reach the valve. Watch the line before retrying. Cancel cannot shut an open valve.',
    11,
  ],
  ['Weekly plan', 'Repeating watering windows stored on the valve once it confirms them.', 13],
];

// Each decision presents two actions and a consequence for the tempting mistake.
const drills = {
  1: [
    [
      [
        'The prepared gateway is still in its box. What goes on first?',
        'Power supply',
        'LoRa antenna',
        1,
        'Keep power unplugged until the antenna is attached.',
      ],
      [
        'Your phone is on guest Wi-Fi, while the installer can open the dashboard fine.',
        'Join the trusted farm Wi-Fi',
        'Pull out the memory card',
        0,
        'Guest Wi-Fi often blocks phones from reaching the local gateway.',
      ],
    ],
    [
      [
        'Your WM1302 SPI and the site both use EU868. Enabled chipset shows SX1302 / SX1303 but the Enabled box is empty. What do you change?',
        'Tick Enabled and leave USB off',
        'Leave Enabled empty and tick USB',
        0,
        'Enabled starts the radio. Enabled chipset tells it which chip to use. This module connects by SPI, so USB stays off.',
      ],
      [
        'The Pi’s setup page opens on a laptop. You can see the footer, but it shows no Gateway ID.',
        'Go straight to field installation',
        'Recheck the shield model and channel plan',
        1,
        'The web page can load even when the radio concentrator is not running.',
      ],
    ],
    [
      [
        'You have a working local login. What tests radio coverage?',
        'A screenshot of the dashboard',
        'Timed reports from a registered probe',
        1,
        'A screenshot can show an old cached value.',
      ],
      [
        'Reports arrive every 15 minutes on the bench, while at the far bed only 09:00 and 09:45 arrive.',
        'Sign off coverage as matching the bench',
        'Investigate the two missed reports at the far bed',
        1,
        'The 09:15 and 09:30 reports never arrived.',
      ],
    ],
  ],
  11: [
    [
      [
        'East beans is ready to test, but nobody has checked the manual shutoff on the map.',
        'Find the shutoff before opening',
        'Try a short opening now',
        0,
        'Even a short test can send water to the wrong bed if you cannot shut off the supply.',
      ],
      [
        'Water starts flowing in the next bed while the screen still says pending.',
        'Tap Cancel and walk away',
        'Shut off the supply and check the map',
        1,
        'Cancel cannot close a valve once water is already running.',
      ],
    ],
    [
      [
        'A test request stays pending and the drip line is dry.',
        'Send a second request right away',
        'Check last contact and watch the line',
        1,
        'The first request can still reach the valve and open it.',
      ],
      [
        'The timer is up and the meter stopped turning, though a few drops still fall at the tail.',
        'Let the line drain and make sure the meter stays still',
        'Send a second opening to test closure',
        0,
        'Water left in the pipe drains slowly after shutoff. Opening the valve again hides whether the first run closed cleanly.',
      ],
    ],
    [
      [
        'The valve reports open for five minutes at an expected 40 L/min, while the meter only moves 0.15 m³.',
        'Flag a 50 L shortfall',
        'Credit the full 200 L',
        0,
        '0.15 m³ is 150 L, not 200 L. Find out why 50 L is missing before trusting the rate.',
      ],
      [
        'Those 150 L watered 100 m², and you have no efficiency estimate yet.',
        'Record 1.5 mm gross only',
        'Record 1.5 mm net',
        0,
        'Losses between the meter and the roots are still unknown.',
      ],
    ],
  ],
  12: [
    [
      [
        'At dawn both probes hit the bed’s refill point, then a shower passes through.',
        'Start the pump immediately',
        'Check the soil under two plants first',
        1,
        'That shower may have wetted the roots since the last probe reading.',
      ],
      [
        'By midday the roots are dry at both spots, fresh readings sit above the refill point, and no more rain is expected.',
        'Wait until the leaves wilt',
        'Use the planned run and recheck the roots',
        1,
        'Waiting for wilting leaves means the crop is already stressed. The refill point is meant to beat that.',
      ],
    ],
    [
      [
        'The agreed threshold is 35 kPa, and a fresh channel reads 37%.',
        'Treat it as past 35 kPa',
        'Find the kPa tension channel and its depth',
        1,
        '37% is volumetric water content, not tension in kPa.',
      ],
      [
        'The tension channel comes from OSI’s WATERMARK integration and reads 38 kPa.',
        'Inspect the bed and plan a manual run',
        'Assume OSI will open the valve automatically',
        0,
        'OSI’s automatic scheduler excludes WATERMARK readings.',
      ],
    ],
    [
      [
        'A 200 mm layer sits at 20% water content against a 25% drained field capacity.',
        'Record a 10 mm deficit',
        'Record a 5 mm deficit',
        0,
        'Multiply the 0.05 difference by the 200 mm layer thickness to get 10 mm.',
      ],
      [
        'The refill limit is 12 mm. Before the next turn, expect 4 mm of crop ET and 1 mm of effective rain.',
        'Skip the next turn without checking',
        'Plan a check at the next turn',
        1,
        '10 + 4 − 1 = 13 mm, which crosses the 12 mm limit. Confirm actual rainfall before watering.',
      ],
    ],
  ],
};

// Prompts for a supervised field demonstration. No farm data is collected.
const recordTask =
  'Pair up with the farm operator. Walk through these tasks on site and keep a paper record of the date, block, and anything still to fix.';
const handover = [
  [
    [
      4,
      'Point to the valve, the beds it waters, and the manual shutoff, then show the same zone on your phone.',
    ],
    [5, 'Pull up a fresh reading, check its timestamp, and feel the soil beside a plant to compare.'],
    [
      11,
      'Watch a planned run with the operator, check both ends of a row, and confirm supply flow stops.',
    ],
    [12, 'Say when you will check again and what you would change if rain falls first.'],
  ],
  [
    [
      1,
      'Ask the owner to sign in on farm Wi-Fi. Check the time zone together and show them the Gateway ID. Keep passwords off the sheet.',
    ],
    [
      3,
      'Match field labels, depths, and channels, then log three expected and actual report times at the farthest bed.',
    ],
    [
      11,
      'Time a supervised run and record meter readings, first and last dripper checks, and the stop time.',
    ],
    [
      13,
      'Have the owner show the next planned run and its confirmation. Assign any open fault to a named person with a retest date.',
    ],
  ],
  [
    [
      0,
      'Mark a part of the field where the probes might miss a drying patch. Show the grower where you would check first and why.',
    ],
    [
      6,
      'Use the meter and your efficiency estimate to check the net depth delivered. Walk to the drippers that filled the cups least.',
    ],
    [
      12,
      'Write a refill rule with depth, unit, threshold, and review date, and walk through what happens after rain or a missed report.',
    ],
    [
      8,
      'Choose two similar beds for a mulch trial. Note the starting moisture and water applied to each. Tell the grower what result would change your advice.',
    ],
  ],
];

// Both the interactive wiki and the script-free phone guide use these helpers.
const escapeText = (text) => text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
const list = (steps) => `<ol>${steps.map((step) => `<li>${escapeText(step)}</li>`).join('')}</ol>`;
const soilTensions = [
  ['Loamy sand', 10, '25–30'],
  ['Sandy loam', 15, '30–40'],
  ['Loam', 20, '35–50'],
  ['Silt loam', 20, '40–60'],
  ['Clay loam', 25, '60–80'],
];
function gatewayExample(example) {
  if (example === 'clients')
    return `<figure class="setup-example">
      <figcaption>Example · OSI-OS-<mark>aabbcc</mark></figcaption>
      <dl><dt>Farm router</dt><dd>192.168.1.1</dd>
        <dt>chirpstack-<mark>aabbcc</mark></dt><dd><strong>192.168.1.43</strong> · wired</dd>
        <dt>Phone</dt><dd>192.168.1.58</dd></dl>
    </figure>`;
  if (example === 'radio')
    return `<figure class="setup-example">
      <figcaption>Example settings · SPI kits</figcaption>
      <dl><dt>Global configuration</dt><dd>Enabled · ON</dd>
        <dt>Enabled chipset</dt><dd>SX1302 / SX1303</dd></dl>
      <dl><dt>Radio label</dt><dd>Shield model</dd>
        <dt>WM1302 SPI</dt><dd>Seeed - WM1302</dd>
        <dt>RAK2287 SPI</dt><dd>RAK - RAK2287</dd>
        <dt>Both kits</dt><dd>USB · OFF</dd>
        <dt>Channel-plan</dt><dd>Match your site</dd></dl>
    </figure>`;
  return '';
}

function reference(i) {
  if (course[i].example) {
    const [prompt, label, explanation] = course[i].example;
    return `<section data-case><h2>What would you do?</h2><p>${escapeText(prompt)}</p>
      <details><summary>${escapeText(label)}</summary><p>${escapeText(explanation)}</p></details></section>`;
  }
  if (course[i].access)
    return `<section class="access"><h2>Find the gateway from your phone</h2>
      ${course[i].access.map(([title, steps, example]) =>
        `<details><summary>${escapeText(title)}</summary>${gatewayExample(example)}${list(steps)}</details>`).join('')}
    </section>`;
  if (i !== 12) return '';
  return `<details><summary>How soil changes the refill point</summary>
    <p>Virginia Cooperative Extension publishes these kPa examples so you can compare soil textures. Pick a local trigger with your advisor for your crop, growth stage, and probe depth.</p>
    <table><caption>Typical soil water tensions (kPa)</caption><thead><tr><th scope="col">Soil</th><th scope="col">After drainage</th><th scope="col">Refill range</th></tr></thead>
    <tbody>${soilTensions
      .map(
        ([name, fc, trigger]) =>
          `<tr><th scope="row">${name}</th><td>${fc}</td><td>${trigger}</td></tr>`,
      )
      .join('')}</tbody></table>
    <p>At 35 kPa, loamy sand can already be past its refill point while clay loam still holds reserve water.</p>
    <a class="source" href="https://www.pubs.ext.vt.edu/content/pubs_ext_vt_edu/en/BSE/BSE-339/BSE-339.html">Virginia Tech · Table 1a ↗</a></details>`;
}

// The phone export also uses these steps for viewers that block scripting.
if (typeof module !== 'undefined' && module.exports)
  module.exports = { course, ids, levels, handover, recordTask, glossary, reference, escapeText, list };
