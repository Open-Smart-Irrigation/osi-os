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
    intro:
      'Follow a drop of water from the pipe to the roots, and a reading from the soil to your phone.',
    minutes: 3,
    technician: [
      'Label a probe and note its reporting interval. Record the reading time at the gateway.',
      'Move the phone from farm Wi-Fi to mobile data. Explain why a locally addressed page may stop loading while reports continue.',
      'Reconnect locally and compare the latest time with your first note.',
    ],
    advisor: [
      'Draw the valve boundaries on a map of soil texture and slope. Mark where each soil unit crosses a boundary.',
      'Walk the proposed sites. Reject atypical wet spots and record which soil and crop stage each site represents.',
      'List any part of the block where you could miss stress even if all your selected probes report wet soil.',
    ],
    steps: [
      'Walk one row. Find the pipe that brings water, the valve that starts and stops the flow, and a dripper that lets water out beside a plant.',
      'Find the soil probe. Its radio sends a reading to a small local computer called the gateway. Open the OSI dashboard on your phone to see what the gateway received.',
      'A zone groups devices for a part of the farm you water together. Draw the beds each valve serves. Mark where the probes sit.',
    ],
    detail:
      'OSI runs locally on a Raspberry Pi gateway. Field devices use LoRaWAN radio. Your browser reaches the gateway over the local network. The cloud can mirror the farm when linked. A reading can arrive even when the internet is down.',
    work: [
      [
        'Follow the two links',
        'Start at the device label and match its ID to the dashboard. Have a second person watch the next scheduled report. If the local page opens but the sample time stays fixed, you have proved browser access only. Check the sensor side separately.',
      ],
      [
        'Map the blind spots',
        'Overlay valve boundaries on a soil map. Where one valve serves two textures, mark the unit likely to dry first and the unit prone to ponding. Record both responses to the same run. Extra sensors improve observation but cannot give a shared valve two run times.',
      ],
    ],
    cases: [
      scenario(
        'Trace the pipe to the last plant. Point to the part that controls water for the whole row.',
        'Which part starts and stops the water?',
        ['The probe', 'The valve', 'The phone screen'],
        1,
        'The valve controls flow. The probe measures conditions where it sits.',
        'Follow the pipe back from the dripper. Which part can block the flow?',
      ),
      scenario(
        'Draw the LoRaWAN link and the local network link separately. Label the gateway where the links meet.',
        'New readings appear locally during an internet outage. Which link is working?',
        ['The radio link to the gateway', 'The cloud connection', 'The phone’s mobile data'],
        0,
        'A fresh field reading on the local dashboard confirms the radio path to OSI. Cloud sync can wait.',
        'Trace the route from the probe to the local computer. Where does that route end?',
      ),
      scenario(
        'A block spans sand and loam. Mark each soil unit and valve boundary. Sample both units before deciding whether they can share one watering plan.',
        'Three probes sit together on the loam. What would improve coverage?',
        ['Average all three', 'Increase the reporting rate', 'Include a representative sandy site'],
        2,
        'Repeated measurements on loam cannot show how the sand dries.',
        'Which part of the block has no probe at all?',
      ),
    ],
  },
  {
    titles: ['Set up the gateway', 'Check the gateway on the bench', 'Plan a commissioning test'],
    topic: 'Gateway assembly and local access',
    group: 0,
    icon: 'box',
    intro: 'Get the dashboard working near the kit before carrying anything out to the field.',
    minutes: 5,
    technician: [
      'Match the board and radio module to the kit list. For a new image, complete the installer guide above.',
      'With the antenna attached and power on, confirm the local address and open the OSI dashboard on the operator’s phone.',
      'Before creating zones, open Settings → Time zone as owner. Set Gateway time zone to the local region and city (for example Europe/Rome), select Save and check the confirmation. This default applies to new zones. Apply to all zones overwrites existing time zones, so use it only if that is your intention.',
      'Record a local login. After registering the sensor in the next lesson, check for a new reading here and at the intended mounting position.',
    ],
    advisor: [
      'Agree with the operator on the farthest block that needs coverage and the longest acceptable gap between readings.',
      'After registration, observe the same sensor near the gateway and at the edge of that block. Compare received times with its configured interval.',
      'Document any missed reports and the part of the block still untested. Decide whether the evidence supports handover.',
    ],
    steps: [
      'These steps assume your installer has already set up the radio and secured the gateway. For a new kit, use the installer guide above. Check for the gateway, its matching radio antenna, an OSI memory card and the supplied power adapter. For a bare board, have the installer fit the radio and prepare the card first.',
      'With power off, seat the card in the Pi’s microSD slot and attach the antenna to the LoRa port. Keep the gateway dry. Connect it to your local router by Ethernet, then use the supplied power adapter.',
      'Join the same network on your phone. Ask the installer for the local address or find the gateway in the router’s device list. Open http://<gateway-ip>:1880/gui with that address in place of <gateway-ip>. Sign in with your farm account.',
      'Setting up a new farm without an account? On the gateway sign-in screen choose “No account? Register here”. Pick a username, enter and confirm a password, then choose Create Account. Sign in when the page returns. If the farm already has an account, ask the administrator how to access OSI. A standard gateway starts with one farm account. If each person needs a separate sign-in, ask the installer to turn that option on.',
    ],
    alternate: [
      'For a Pi 4B and RAK2287 SPI module with its matching Pi HAT, use the rpi4 OSI factory image. Confirm the radio and local frequency plan match. Prepare the card in steps 2 and 3 below. Replace steps 4–6 and 9 with the RAK instructions here.',
      'With power unplugged, seat the RAK2287 in the HAT’s keyed mini PCIe socket and secure it. Align the HAT with both rows of the Pi header. Match the LoRa and GPS leads to their own marked sockets and attach both antennas before power. Check the fit against the RAK hardware diagram. Insert the flashed card, leave Ethernet unplugged and connect the Pi supply last. Now follow steps 7 and 8 below.',
      'In ChirpStack → Concentratord, choose SX1302 / SX1303 and RAK - RAK2287. Leave USB off for SPI. Select the site’s Channel-plan. Keep the model defaults for this kit. Continue with Save & Apply and the checks in steps 10 and 11. After registration, look for a new sensor report.',
    ],
    setup: [
      'Check the label first. These steps use a Pi 4B and a Seeed WM1302 SPI radio. If you have a RAK2287 SPI kit, open the alternative instructions above and use those for the hardware and radio settings.',
      'For a new gateway only, get the OSI factory image for the board from OSI releases. Use the rpi5 image for Pi 5 and the rpi4 image for Pi 4, 400, 3 or 2. Check the release notes for your kit.',
      'Use Raspberry Pi Imager to write the downloaded .img.gz to a blank microSD card. Confirm the target before writing. This erases the selected card. Keep any card with farm records separate.',
      'Worked kit for a European site using EU868: Raspberry Pi 4B, Seeed WM1302 Pi HAT (adapter board), WM1302 EU868 SPI module and matching LoRa antenna. Check the label on each part. Other countries and USB modules need different settings.',
      'Unplug power. Slide the keyed module into the HAT socket and secure it with its screws. Seat the HAT squarely across both rows of the Pi’s 40 pins. Check for a row or end pin left outside the socket. Fit the supports so the boards stay apart.',
      'Align the antenna lead directly over the module’s round U.FL antenna connector and press straight down. Stop if it resists. Attach the matching aerial, support the lead and insert the flashed card. Connect the Pi 4 supply last. Leave Ethernet unplugged for setup.',
      'On your phone, join OSI-OS-<mac> using the suffix for this gateway. Before travelling, get the setup Wi-Fi password from the OSI README, Path A, step 4. Stay connected even if the phone reports no internet.',
      'Open http://192.168.0.1 on that network. Sign in to the router as root using the kit’s initial login instructions. On a fresh image with no password set, follow the prompt to set a private Router Password under System → Administration before joining the farm network.',
      'Open ChirpStack → Concentratord. Under Enabled chipset select SX1302 / SX1303. On its tab set Shield model to Seeed - WM1302. Leave USB off for SPI. Choose the EU868 Channel-plan for this example. Check your local plan and device region before applying.',
      'Choose Save & Apply. Refresh after startup. Look for a Gateway ID at the bottom of the page. The footer is hidden on narrow phones. Turn the phone sideways or use a laptop to get a view wider than 600 pixels. If the visible footer still reports an error, recheck the model, interface and plan. Disconnect power before inspecting the fit. Once the ID appears, connect Ethernet and check local access below.',
      'With the operator on the same trusted network, find the Pi in the router’s device list. Open http://<gateway-ip>:1880/gui using that address. For a new farm, choose “No account? Register here”, enter a username and matching passwords, then Create Account. Sign in on return. The first account is the farm administrator. Public registration then closes. Keep the router login separate. Once wired access works, ask the installer to switch off the setup Wi-Fi if the farm no longer needs it.',
    ],
    detail:
      'Use a trusted farm network. If the page will not open, check power and the Ethernet link, confirm the current address and check that the phone is on the same network. Guest Wi-Fi may keep devices apart. Mount the gateway above splash height, under cover, with the antenna clear of metal. Keep the power supply dry and give the Pi room to cool.',
    work: [
      [
        'Separate power, network and radio',
        'Work from the gateway out. Check that the board has power and finishes booting. Confirm the router lists the gateway and open its local address. After registration, test a known device beside the gateway. Keep the same device and reporting interval when you repeat the test outside.',
      ],
      [
        'Define acceptance before installation',
        'Agree on a record for each test site. Include the planned reporting interval, the times of several consecutive reports and a local operator’s initials. Repeat from the most distant site. One report near the gateway gives little evidence about service at the far end.',
      ],
    ],
    cases: [
      scenario(
        'Bookmark the local dashboard. Show another person how to open it from the farm Wi-Fi.',
        'Your phone is using mobile data only. How do you reach the local address?',
        ['Move closer to the probe', 'Join the farm Wi-Fi', 'Change the valve name'],
        1,
        'The local address works from the gateway’s network. The phone does not talk directly to the probe.',
        'The address is local. Which network is the gateway using?',
      ),
      scenario(
        'Record the gateway address, network name and a successful local login. Recheck from the operator’s usual phone.',
        'A wired laptop opens OSI. A phone on guest Wi-Fi cannot. Check first for…',
        ['A missing soil probe', 'An incorrect sensor type', 'Network isolation'],
        2,
        'Guest networks often block access to local devices. Confirm access on the trusted network.',
        'The laptop works. What is different about the phone’s route to the same page?',
      ),
      scenario(
        'Define a handover test for a farm with unreliable internet. Include a local login and a new field reading with its time and location.',
        'Which result demonstrates local monitoring during an internet outage?',
        ['A new time-stamped local reading', 'A saved dashboard image', 'Yesterday’s cloud chart'],
        0,
        'A fresh sample shows the local path still works. A saved image can hide an outage.',
        'What would change on screen if a probe sent a new report right now?',
      ),
    ],
  },
  {
    titles: ['Add your first sensor', 'Register a LoRaWAN device', 'Verify device identity and units'],
    topic: 'Device registration and DevEUI',
    group: 1,
    icon: 'sensor',
    intro: 'Match the label on the sensor to the name you will see on the dashboard.',
    minutes: 4,
    technician: [
      'Open Add → Add device as owner. Match Device Type to the model label before entering a location-based name.',
      'Copy the 16-character DevEUI. If required, enter the matching 32-character AppKey privately on the gateway. Select Add Device.',
      'Activate the sensor. Record which channel arrives, the unit and the time.',
      'Once the KIWI is assigned to a zone, use the gear on its device card. Under Desired interval (minutes), enter the agreed whole minutes, for example 15. Choose Apply interval. The request is pending until the sensor receives it. Verify the spacing of several new reports before leaving.',
    ],
    advisor: [
      'Pick one physical probe. Trace its field tag to the registered device and channel.',
      'Check the displayed units against the probe specification. Set aside any series whose identity or depth you cannot confirm.',
      'Compare a wetting event with the expected direction of change for that measurement. Record uncertainties before combining series.',
    ],
    steps: [
      'As the farm owner, open Add → Add device. On an empty dashboard you can use Add Device directly. If your farm uses separate accounts and yours is read-only, ask the owner to register the device.',
      'Choose the exact Device Type. Under Device Name, use a spot you can find again, such as “East beans, row 4”. Copy the DevEUI, the device ID with 16 digits or letters A to F.',
      'If your setup needs an AppKey, enter the private 32-character key supplied for that device in OSI only. Select Add Device. Activate the sensor as its manual describes and check for a new report before leaving the bench.',
    ],
    detail:
      'For a KIWI with the magnetic switch described in the v2 guide, hold the supplied magnet on its mark for five seconds, then move it away for at least three seconds. Allow up to ten minutes for the first join. Other models have different wake-up steps. A listing alone does not prove reception. If no report arrives after its normal interval, check the battery, activation procedure, model and label with the installer. Keep private keys out of field notes and photographs.',
    work: [
      [
        'Separate registration from reception',
        'For a device that never reports, compare its label with the selected type and DevEUI. Confirm the installer has provisioned the matching key and frequency region. For a device that worked on the bench, retest at the original location before changing settings.',
      ],
      [
        'Check the measurement chain',
        'For each field tag, write down the model, physical quantity, unit and first plausible change after wetting. Tension usually falls as the soil wets. Volumetric water content usually rises. If both rise at the same depth, check timing and channel identity before fitting a relationship.',
      ],
    ],
    cases: [
      scenario(
        'Put a place name on the sensor tag and use the same name on screen.',
        'Two sensors look alike. What tells you which one you are holding?',
        ['The crop name', 'The battery level', 'The DevEUI on the label'],
        2,
        'Each device has its own ID. Match the label before you bury a probe.',
        'Look for the code that stays with the sensor when you move it.',
      ),
      scenario(
        'Match the hardware model to the catalog. For a STREGA valve, also match the generation on the unit. Record the first report time for each sensor.',
        'The device appears in the list. What finishes the bench check for a sensor?',
        ['A fresh, plausible reading', 'A new zone name', 'A photograph of the box'],
        0,
        'Registration creates an entry. A fresh report checks communication and gives you a value to inspect.',
        'What evidence could only arrive after the sensor joined the network?',
      ),
      scenario(
        'Record model, channel, unit and installed depth for every series. Distinguish an SDI-12 probe’s volumetric water content reading (%) from a tension reading (kPa).',
        'Two sensors both read 25, one in % and one in kPa. Can you pool the values?',
        ['Yes, the digits match', 'No, they measure different properties', 'Yes, if the depth matches'],
        1,
        'Water content measures how much water occupies the soil. Tension describes how tightly the soil holds it.',
        'Think about what each instrument actually measures before comparing the numbers.',
      ),
    ],
  },
  {
    titles: ['Place a soil probe', 'Install and map probe depths', 'Choose representative root zones'],
    topic: 'Probe placement and soil contact',
    group: 1,
    icon: 'sprout',
    intro: 'Find a spot that gets the same water as most of the plants in the row.',
    minutes: 5,
    technician: [
      'Check reception at the proposed site and mark buried services before digging. Follow the probe manual for preparation.',
      'Measure the offset from the dripper and the depth from the soil surface. Match each cable to its input while you can still see it.',
      'Seat the probe firmly. After assigning the KIWI to a zone in the next lesson, choose the gear on its card. Match SWT 1 depth (cm) and SWT 2 depth (cm) to your cable map. Leave unused channels blank. Choose Save sensor depths and reopen to check.',
    ],
    advisor: [
      'Expose a small section of the row and measure where roots are active. Mark the edge of the wetted strip.',
      'Select depths that sample those roots and a point near their lower limit. Repeat in a second representative area.',
      'Revisit the depth plan when the crop enters a different growth stage. Note any period when a probe sat below active roots.',
    ],
    steps: [
      'After a normal watering, look beside a typical plant to see how far the damp soil spreads. Avoid a leaking dripper, a wheel track or a low spot where water collects.',
      'Pick a spot among active roots inside that damp patch. Confirm a new report reaches the gateway from there before digging. Check for buried lines.',
      'Follow the probe manual for preparation and orientation. Fit the sensing surface firmly against soil without air gaps. Mark the spot and record each channel’s depth below the surface in centimetres.',
    ],
    detail:
      'For an IRROMETER WATERMARK probe, wet and dry the sensing tip two or three times in advance if possible. Soak it for at least five minutes just before installation. Mix local soil and water into a thin mud. Coat the white sensor body, add mud at the bottom of the hole, seat the probe and fill around it with the same mixture to keep out air. Keep the radio dry. Other probes may need different preparation. Where soil texture changes, check each area separately. Keep the distance from the dripper consistent when comparing sites. Check contact again if readings barely move through wetting and drying.',
    work: [
      [
        'Check the channel map',
        'Sketch the ground line and each cable. Record the distance from the emitter as well as depth. Two probes at the same depth can respond differently if one sits outside the wetted strip. Photograph the layout before closing the hole, keeping private labels out of view.',
      ],
      [
        'Separate vertical and lateral effects',
        'To study downward movement, keep the horizontal offset from the emitter similar across depths. To study lateral spread, hold depth constant and vary that offset. Changing both at once makes a delayed response difficult to interpret.',
      ],
    ],
    cases: [
      scenario(
        'Look at the wet patch around a working dripper. Find roots inside it.',
        'Which spot best represents the row?',
        ['Beside typical roots in the wet patch', 'Under a leaking joint', 'On the dry footpath'],
        0,
        'A leak stays unusually wet. The path may stay dry even when roots have enough water.',
        'Imagine checking the soil beside ten healthy plants. Which spot would look most like those ten?',
      ),
      scenario(
        'Sketch the cable route and channel order before backfilling. Compare installed depths with the device settings in OSI.',
        'A probe sits loose in a wide hole. What comes first?',
        ['Average a week of readings', 'Change the depth label', 'Refit it for firm soil contact'],
        2,
        'An air gap separates the sensor from the soil it should measure.',
        'Can the sensing surface follow changes in the soil across an air gap?',
      ),
      scenario(
        'For an example 60 cm active root zone, consider 20 and 40 cm as starting depths. Verify root distribution in the field and revise for crop stage.',
        'Roots occupy only the top 25 cm at emergence. What is the limit of a 40 cm probe?',
        [
          'It measures all active roots',
          'It mainly describes soil below current roots',
          'It gives the surface evaporation rate',
        ],
        1,
        'Deep readings add context. Check moisture where the young roots actually reach.',
        'Sketch the root tips and the probe on the same depth scale.',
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
    intro: 'Group the right sensor and valve under a name you recognise in the field.',
    minutes: 4,
    technician: [
      'Use Add → Add zone and give the block the same name as on the valve map. Select Create Irrigation Zone.',
      'Register a new STREGA through Add → Add device with its own DevEUI, key if required and correct Valve generation. For each registered unit use + Device → Assign existing → Assign Device on the right zone.',
      'Open Configure. Check Timezone against the farm location. Check units for area, flow and efficiency. Save, reopen and verify against your field record.',
    ],
    advisor: [
      'Measure the area actually served by the valve. Exclude paths and other blocks from the irrigated area.',
      'Compare that area with Configure → Area (m²). Find out how the irrigation efficiency estimate was obtained.',
      'Recalculate a recorded application with the measured area. Report how much the estimate changes across plausible efficiencies.',
    ],
    steps: [
      'Trace one valve to the beds it serves. As owner, choose Add → Add zone. Enter a Zone Name such as “East beans” and select Create Irrigation Zone.',
      'For a new STREGA valve, first use Add → Add device. Match Device Type and Valve generation (Gen-1 or Gen-2) to its label. Enter its own name, DevEUI and required key privately. Choose Add Device. Check for recent contact before use.',
      'On that zone card, choose + Device → Assign existing. Select your unassigned sensor and choose Assign Device. Repeat for the matching registered valve. Check the names against your sketch.',
      'Open Configure on the zone card. Check Timezone with the installer. Choose the crop and irrigation method. Check Area (m²) and Irrigation efficiency (%) with the installer. Leave unknown values for a field check. Review the saved zone before setting any watering schedule.',
    ],
    detail:
      'Use New device only for equipment you have yet to register. If a registered sensor is missing from the picker, check its current zone. Reassign only after confirming which beds depend on it. A shared pipe can limit what you can control separately.',
    work: [
      [
        'Check calibration units',
        'Run only this zone. Subtract the starting meter reading from the final reading. Multiply cubic metres by 1,000 to get litres, then divide by the elapsed minutes. For example, 0.8 m³ in 10 minutes gives 800 ÷ 10 = 80 L/min. Enter your measured rate under Irrigation calibration → Flow rate (L/min). Record the Measurement method. Reopen the zone and verify the saved values.',
      ],
      [
        'Report a range',
        'An efficiency estimate of 75% to 85% puts the same 12,000 L on 2,400 m² between 3.75 and 4.25 mm net. Document the basis for the efficiency value. Keep the meter volume with the estimate so another advisor can recalculate it.',
      ],
    ],
    cases: [
      scenario(
        'Read the zone card aloud as you point to the beds it should water.',
        'Your sensor is already registered and unassigned. Which tab puts it in East beans?',
        ['New device', 'Assign existing', 'Add zone'],
        1,
        'Assign existing links the device you already added.',
        'You already did the registration on the bench. What still needs linking?',
      ),
      scenario(
        'Compare the zone card with the physical valve label. Check area in m². Under Irrigation calibration use measured zone flow in L/min when available.',
        'A registered valve is missing from Assign existing. Where do you look first?',
        ['The rainfall chart', 'The crop calendar', 'Other zone cards'],
        2,
        'A device already assigned elsewhere will not appear as unassigned. Confirm the map before moving it.',
        'The picker lists equipment that is free to assign. Where might the valve already be listed?',
      ),
      scenario(
        'Estimate net depth as litres × efficiency fraction ÷ irrigated m². For 12,000 L at 85% on 2,400 m², the estimate is 4.25 mm.',
        'Someone enters the whole 4,000 m² parcel instead. What depth will the same calculation give?',
        ['2.55 mm', '4.25 mm', '7.08 mm'],
        0,
        '12,000 × 0.85 ÷ 4,000 = 2.55 mm. The larger area understates depth by 40%.',
        'Keep the same litres and efficiency. Replace only the area in the denominator.',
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
    intro: 'Check the time on a reading before you use it to make a watering decision.',
    minutes: 4,
    technician: [
      'Open Data. Select the device and choose a range that includes a known watering event. Use Raw where available.',
      'Check the last report time against the expected interval. Mark missing samples, including any from the rain gauge.',
      'When two gauges serve the zone, open Configure → Rain gauge for this zone. Choose the representative gauge and save. OSI recalculates eligible days within the last 30 days. Totals recorded before OSI tracked rain coverage stay unchanged. Missing days stay blank. Record the change before comparing past totals.',
      'Confirm delivery at both ends of the line during the next planned run. Compare that observation with the event record.',
    ],
    advisor: [
      'Get the operator’s start and stop times, time zone and affected beds. Align those times with the raw sensor series.',
      'Bracket the first change at each depth between consecutive valid samples. Flag intervals that contain gaps.',
      'Compare those intervals with the field observations. Report where you can establish the order of responses and where you cannot.',
      'Verify the rain instrument and units. In MOD9 a Dragino LSN50 counts tips. At the assumed 0.2 mm per tip, 38 tips give 7.6 mm. With a 0.5 mm bucket, those same tips represent 19 mm. Document and resolve a factor mismatch before using the daily balance.',
    ],
    steps: [
      'Open Data and find the zone and sensor. On a history card, open the chart and choose a period that includes the last watering. On desktop with Data analysis, pick the channel under Series and use Raw for individual samples.',
      'Check the most recent time against the sensor’s normal reporting interval. Look for missing reports or a calibration warning. A blank rain record leaves rainfall unknown. If OSI asks you to choose between two gauges, check which one covers this bed. Adding their readings would count the same storm twice.',
      'Write down when watering started and stopped. Inspect the first and last drippers during a supervised run. Compare the soil by hand with readings at each depth over the next wetting and drying cycle.',
    ],
    detail:
      'For a timed STREGA run, verify that flow starts in the intended beds and stops at the end. Agree on a manual shutoff plan with the operator beforehand. A command record alone cannot show that water reached a plant.',
    work: [
      [
        'Use a known event',
        'Ask the operator to note the exact start and end of the next planned watering. Check that the zone clock agrees with the field log. Compare raw reports before and after the event. If time stamps advance but values stay fixed, inspect contact and sensor configuration.',
      ],
      [
        'Distinguish a gap from a delay',
        'Suppose the shallow probe reports at 08:00 and 08:15. The 08:15 value is lower. You can place the observed change within that interval. If the deeper probe missed its 08:15 report, you cannot rank the two response times from those samples.',
      ],
    ],
    cases: [
      scenario(
        'Check the time of the last report and walk the row before relying on the number.',
        'The rain chart has a gap during last night’s storm. How much rain fell?',
        ['None', 'Exactly yesterday’s amount', 'The chart cannot tell us'],
        2,
        'A gap means no usable report. Check a local gauge or field conditions.',
        'Can a gauge tell you what happened while it was silent?',
      ),
      scenario(
        'Compare arrival times on the bench and at the final site. If the link fails only after moving, check placement and radio coverage before changing registration.',
        'Which observation confirms delivery at the tail of a line?',
        ['A command was accepted', 'Water collected from the last dripper', 'The zone card exists'],
        1,
        'A closed supply or blocked line can leave plants dry even if a command was accepted.',
        'What could you see at the last plant even with your phone switched off?',
      ),
      scenario(
        'Align raw samples with the run log. Mark gaps and compare response timing across depths before summarising the day.',
        'A daily mean looks flat after a short run. What is the next check?',
        ['Inspect raw samples around the run', 'Declare a failed valve', 'Fill gaps with zero'],
        0,
        'A daily average can hide a short response. Pair time-stamped readings with a physical flow check.',
        'How long was the event compared with the time span of one point on the chart?',
      ),
    ],
  },
  {
    titles: ['Check water along a row', 'Measure flow and delivery', 'Estimate application depth'],
    topic: 'Drip uniformity, flow and depth',
    group: 2,
    icon: 'drop',
    intro: 'Use cups and a timer to find out why the far end of a row looks dry.',
    minutes: 3,
    technician: [
      'Select emitters with the same nominal rate at the head, middle and tail of several lines.',
      'Time each catch equally. Label the cups by position and measure the volume in each. Repeat suspicious results.',
      'Compare the pattern with the whole-zone meter reading. Record the flow with the tested outlet configuration.',
    ],
    advisor: [
      'Convert the target net depth to litres using irrigated area and the estimated application efficiency.',
      'Use a measured whole-zone flow to convert gross litres to total minutes.',
      'Compare that average with low catches. Record whether distribution or infiltration limits the proposed application.',
    ],
    steps: [
      'Place matching cups under drippers of the same rating near the start, middle and end of the line. Collect water for the same length of time at each spot.',
      'Compare the amounts. Repeat at neighbouring drippers. If the far cups consistently get less, check for blockages or a pressure problem before extending the run.',
      'To measure the whole zone, take the difference between meter readings with only that zone running. Divide litres by elapsed minutes to get litres per minute.',
    ],
    detail:
      'One litre spread over one square metre gives 1 mm of water. Gross depth is total litres divided by area in m². Multiply by the estimated fraction that reaches its intended use to estimate net depth. A zone average can hide dry patches.',
    work: [
      [
        'Measure more than one line',
        'Take equal-time catches from comparable emitters across laterals. Record each volume and its location. Several low catches along one lateral point to a different inspection than one low catch between two normal ones.',
      ],
      [
        'Check distribution before recommending time',
        'For eight equal-time catches of 60, 70, 90, 90, 95, 95, 100 and 100 mL, the low quarter averages 65 mL. The overall mean is 87.5 mL. Low-quarter distribution uniformity is about 74%. This small teaching sample illustrates the calculation. Use a field sampling protocol for an audit.',
      ],
    ],
    cases: [
      scenario(
        'Line up the cups in field order. Compare the lowest cup with the others.',
        'The first cup has twice as much as the last. What should you do first?',
        ['Check the line and drippers', 'Double every run', 'Move the last cup to the start'],
        0,
        'Extra time also gives the wetter plants more water. Find the reason for the difference first.',
        'Which end of the row would get too much if you simply ran the water longer?',
      ),
      scenario(
        'Read the zone meter before and after a stable ten-minute test. Record the date and which outlets were open.',
        'The meter advanced by 800 L in 10 minutes. What zone flow would you record?',
        ['8 L/min', '80 L/min', '800 L/min'],
        1,
        '800 litres divided by 10 minutes gives 80 L/min. One dripper’s rate would describe only that outlet.',
        'You need litres for one minute. How many minutes did the meter test cover?',
      ),
      scenario(
        'For 6 mm net over 2,400 m² at 85% efficiency, gross volume is 6 × 2,400 ÷ 0.85 ≈ 16,941 L. Use measured zone flow. Check infiltration and runoff before planning any run.',
        'At a steady 80 L/min, what total time does that volume represent?',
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
    intro: 'Watch what happens at two depths as water moves through soil.',
    minutes: 4,
    technician: [
      'Check the unit and installed depth for both channels. Mark the last valid sample before watering.',
      'Find the first lower tension reading after the event on each channel. Note any missed reports.',
      'Repeat on the next cycle. If the response order reverses, inspect cable labels, probe contact and possible flow down cracks.',
    ],
    advisor: [
      'Separate the records by position, depth and unit. Identify which depths currently contain active roots.',
      'Inspect each trace around a known event. Distinguish a change in the shallow layer from a change throughout the profile.',
      'If a pF summary is needed, combine comparable samples in kPa first. Retain the original samples with their times.',
    ],
    steps: [
      'Check the unit beside the reading. Soil water tension in kilopascals (kPa) tells you how tightly soil holds water. On the same probe, rising tension usually means drying.',
      'Compare a shallow and a deeper probe before and after watering. A fall in shallow tension suggests wetting there. The deeper probe may respond later.',
      'Check the soil near the roots. A single number cannot tell you when to water every crop. Compare several cycles with crop condition and local advice.',
    ],
    detail:
      'Water content (%) and tension (kPa) describe different properties. The relationship depends on the soil. OSI displays positive tension magnitudes. Its pF scale uses log₁₀(kPa) + 1 for positive values. Keep the original kPa for calculations.',
    work: [
      [
        'Read the order of changes',
        'Mark the first drop in tension at each depth during the same event. Check reporting intervals and gaps. If the deep channel appears to respond first, verify the wiring map. Water may also follow a crack or the installation hole.',
      ],
      [
        'Keep the shape of the profile',
        'A shallow rise with stable deep tension can reflect surface drying while deeper soil stays moist. Compare the active rooting depth with the location of each sensor. A single mean across depths could conceal stress in a young crop.',
      ],
    ],
    cases: [
      scenario(
        'Find yesterday’s and today’s readings on the same probe. Check whether the soil feels different.',
        'Tension rose from 18 to 35 kPa. Which change fits?',
        ['The soil got wetter', 'The soil dried', 'Rain doubled'],
        1,
        'As soil dries, roots work harder to take up water. Higher tension reflects that change.',
        'Does a plant need to pull harder or less hard as the bed dries?',
      ),
      scenario(
        'Match each channel to its installed depth. Compare the time of the first response after watering at each depth.',
        'The shallow reading falls first. The deep reading has not moved yet. What can you say?',
        ['The shallow layer shows wetting', 'Water has passed all roots', 'The deep sensor is broken'],
        0,
        'A deeper response may lag. Check later reports and soil contact before diagnosing a fault.',
        'Which layer has actually changed so far? A later report might tell you more.',
      ),
      scenario(
        'Keep depths separate. For two equally weighted samples from one channel, aggregate in kPa before converting to OSI’s logarithmic pF display.',
        'For 10 and 100 kPa, what is the pF of mean tension?',
        ['2.50', '3.00', 'About 2.74'],
        2,
        'The mean is 55 kPa. log₁₀(55) + 1 ≈ 2.74. Averaging the displayed pF values would give 2.50.',
        'Find the mean in the original unit before taking the logarithm.',
      ),
    ],
  },
  {
    titles: ['Try mulch on one bed', 'Track a soil cover trial', 'Design a paired cover trial'],
    topic: 'Regenerative farming and ground cover',
    group: 4,
    icon: 'leaf',
    intro: 'Compare two beds to see how much difference soil cover makes on your farm.',
    minutes: 3,
    technician: [
      'Choose two similar beds and verify equivalent delivery with timed catches. Mark the sensor positions.',
      'Log the date and area mulched. Keep probe depths and emitter offsets alike in the two beds.',
      'Record both beds at the same hour after each run. Flag rain, cultivation or equipment changes that could affect the comparison.',
    ],
    advisor: [
      'Define the outcome and choose pairs of strips that share soil type, crop stage and exposure.',
      'Measure both strips before treatment. Randomly assign mulch to one side of each pair and record the water applied per square metre.',
      'Compare the change within each pair. Report the range across pairs and check whether one unusual site drives the result.',
    ],
    steps: [
      'Choose similar beds with the same crop, soil and exposure. Check how they dry after watering before changing either bed.',
      'Leave suitable clean crop residue on the surface of one bed as mulch. Keep the other under your usual practice. Give both the same depth of water and record rain.',
      'Check both beds at the same depth and time each day. Record soil feel, tension if available and how the plants look. Use Log activity if Journal is enabled, or keep a paper log.',
    ],
    detail:
      'Residue can shade the surface and slow evaporation. A living cover also takes up water as it grows. In a dry season, review when to end the cover crop with a local advisor so the next crop has enough water.',
    work: [
      [
        'Keep the comparison repeatable',
        'Mark the two observation points so another person can find them. Use the same measurement time and units. Record any leaks, cultivation or change in crop cover. Flag affected dates before comparing drying rates.',
      ],
      [
        'Choose an outcome before the trial',
        'For a fixed water input, compare the change in tension at matched depths over the same interval. To study water savings, hold the crop condition target constant and compare applied depth instead. Record yield and any signs of stress. A slower rise in tension alone cannot establish a saving.',
      ],
    ],
    cases: [
      scenario(
        'Lift a corner of mulch and feel the soil. Check the other bed at the same depth.',
        'Which comparison gives mulch a fair test?',
        [
          'A shaded bed and a sunny bed',
          'This bed and last year’s crop',
          'Similar beds watered equally',
        ],
        2,
        'Matching the beds makes it easier to see what changed when you added mulch.',
        'Which two beds differed least before the mulch went on?',
      ),
      scenario(
        'Match probe depths and distances from drippers. Log the start date, rainfall and litres per square metre on both strips.',
        'The strips have different areas and flow rates. What should match?',
        ['Water depth applied', 'Valve minutes', 'Total litres'],
        0,
        'Compare litres per square metre with similar delivery losses. Equal run times can deliver different depths.',
        'Divide litres by the area of each strip and compare what reaches each square metre.',
      ),
      scenario(
        'Repeat paired strips across the field. Randomly choose the mulched side within each pair. Record a baseline, then compare change within each pair across several drying cycles.',
        'The covered strip started wetter. Which analysis best accounts for that?',
        [
          'Compare final readings alone',
          'Compare changes from baseline within pairs',
          'Discard the first week without checking it',
        ],
        1,
        'The initial difference predates treatment. Compare changes and report variation across pairs before recommending a wider trial.',
        'Sketch both starting values alongside the final values. What changed within each strip?',
      ),
    ],
  },
  {
    titles: ['Watch water soak in', 'Run a paired ring test', 'Interpret infiltration rates'],
    topic: 'Infiltration and surface crusts',
    group: 4,
    icon: 'drop',
    minutes: 4,
    intro:
      'After a shower, one bed has puddles and another has none. Find out how quickly water enters each surface.',
    steps: [
      'Choose a bare patch and a covered patch on similar soil. Check whether one feels wetter before you start.',
      'Set a 15 cm inside-diameter ring about 7.5 cm into each patch. Keep the surface inside intact. Lay a thin plastic sheet inside to protect the surface during the pour.',
      'Pour 442 mL onto the sheet for a 25 mm layer. Pull the sheet out gently and time until the water disappears. Repeat with a second equal pour and compare the second times at several spots.',
    ],
    technician: [
      'Use a ring 15 cm across inside, set 7.5 cm deep. Match starting moisture across sites. Avoid fresh footprints. Record any surface crust.',
      'Pour 442 mL (25 mm) onto a plastic liner and withdraw it gently. After it enters the soil, time a second pour of the same depth. Discard a test if water leaks around the ring.',
      'Record the second time, water depth and site. Repeat at several matched pairs before comparing the treatments.',
    ],
    advisor: [
      'Pair sites by soil texture, slope and starting moisture. Record recent traffic and the fraction of soil covered.',
      'For each timed pour, divide depth in mm by elapsed minutes and multiply by 60 for the average rate in mm/h.',
      'Compare rates within pairs and inspect variation between pairs. Check runoff during a real irrigation before advising on a change to the application rate.',
    ],
    detail:
      'Infiltration measures how fast water enters soil. The test cannot tell you how much stays near the roots. A single ring allows sideways movement, and the rate can change as the soil wets.',
    work: [
      [
        'Check the slow spot',
        'Inspect the soil surface after the test. A crust, traffic or an initially wetter patch could explain a difference. Repeat away from wheel tracks before blaming the treatment.',
      ],
      [
        'Report a time window',
        'A 25 mm pour that enters in 15 minutes averages 100 mm/h over those fifteen minutes. A longer run may produce a lower rate as the soil wets. Report the test depth and time alongside the rate.',
      ],
    ],
    cases: [
      scenario(
        'Look for places where water runs off the bed into the path.',
        'One patch was already soaked. How can you make the comparison fairer?',
        [
          'Pour more on the dry patch',
          'Find patches with similar starting moisture',
          'Time the wet patch only',
        ],
        1,
        'The starting moisture affects how fast the next pour enters.',
        'Think about the room left for water in each patch before the pour.',
      ),
      scenario(
        'Write the site ID on the timing sheet before each test.',
        'Water escapes along the ring edge. What belongs in the record?',
        ['A high infiltration rate', 'Zero minutes', 'A failed test and a repeat nearby'],
        2,
        'Water escaping past the ring makes the measured time too short.',
        'Where did the water go? The timer counts every route out of the ring.',
      ),
      scenario(
        'Compare two 25 mm pours that entered in 15 and 60 minutes.',
        'What were the average rates during those pours?',
        ['100 and 25 mm/h', '25 and 100 mm/h', '15 and 60 mm/h'],
        0,
        'Divide 1,500 by 15 or 60 to get 100 or 25 mm/h. Neither rate establishes a safe irrigation setting.',
        'For each pour, multiply 25 by 60 and divide by its own time in minutes.',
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
    intro:
      'A living cover can shade the ground while its roots still take up water. Check the soil where your next crop will start.',
    steps: [
      'Mark the date you expect to plant. Look at how much green cover is still growing.',
      'Check the soil at seed depth and a little deeper. Compare with a nearby strip of similar soil where the cover has already stopped growing.',
      'If the seedbed is drying and rain is uncertain, discuss ending the cover sooner with your local advisor. Check the seedbed again before planting.',
    ],
    technician: [
      'Mark comparable sites under live cover and under residue. Check that both sensors report the same unit at the same depth.',
      'Record the last day of active growth and the date the cover was cut or otherwise managed. Inspect for regrowth.',
      'Log rain, watering and soil readings through planting. Flag any sensor moved during field work and record its new depth.',
    ],
    advisor: [
      'Identify the water needs of the next crop at emergence and the likely interval between ending the cover and planting.',
      'Compare a dry forecast with a timely-rain scenario. Use observed seed-zone drying, deeper water and available irrigation to decide when to reassess.',
      'Agree on a field observation that would bring the decision forward. Record emergence and residual ground cover after planting to evaluate the trade-off.',
    ],
    detail:
      'A growing cover uses water through transpiration. After growth ends, surface residue can still reduce evaporation. Timing depends on local weather, species, crop sequence and available water.',
    work: [
      [
        'Check for a broken comparison',
        'After field work, a shallow probe may sit closer to the surface. Verify its depth before treating a sudden rise in tension as a change in water use.',
      ],
      [
        'Compare two seasons cautiously',
        'More biomass can leave more surface protection, but another week of growth also uses water. Compare seed-zone moisture and emergence at a similar planting stage. Note rainfall differences between years.',
      ],
    ],
    cases: [
      scenario(
        'Lift the residue and feel the soil at the depth where you plan to sow.',
        'Why check under a green cover even when the ground looks shaded?',
        ['Shade guarantees wet soil', 'Growing roots still use water', 'Green leaves measure rainfall'],
        1,
        'Shading can slow evaporation while the living cover continues taking up water.',
        'What are the living roots doing while the leaves shade the soil?',
      ),
      scenario(
        'Mark the day equipment passed the sensor in the field log.',
        'A probe moved during cutting. What should you verify first?',
        ['Its depth and contact', 'The colour of the chart', 'Last year’s planting date'],
        0,
        'A change of position can shift readings even when moisture has barely changed.',
        'Could the same instrument now be measuring a different layer?',
      ),
      scenario(
        'The next crop depends on rain and the shallow layer is drying faster than expected.',
        'Which observation most strongly supports reconsidering a planned delay?',
        [
          'A higher residue target',
          'One wet reading below the seed zone',
          'Continued seed-zone drying with no reliable replenishment',
        ],
        2,
        'The next crop needs water near its seed. Recheck the field and weigh the cost of further cover growth against establishment risk.',
        'Look at the water available to the next crop where its seed will sit.',
      ),
    ],
  },
  {
    titles: ['Watch a valve open and stop', 'Commission a timed STREGA run', 'Audit first delivery'],
    topic: 'STREGA valves, timed openings and cancellation',
    group: 1,
    icon: 'clock',
    minutes: 5,
    intro:
      'Stand where you can see the water arrive. Ask a second person to watch the far end of the row.',
    steps: [
      'Find the valve on your map and check its name on the zone card. Agree who will shut off the supply by hand if water goes to the wrong bed or fails to stop. Postpone the test if nobody can do that.',
      'Check for another run due soon. As owner, scroll below the zones to Valve control. Choose Open on the STREGA valve. For a short supervised test, select Custom and enter the agreed Duration (min). Read back the name and minutes before choosing Open for that duration.',
      'Wait for the valve to receive the request. Watch the first dripper, the last dripper and the neighbouring bed. If nothing starts, check contact and the water supply before asking for another run.',
      'The valve times its own close. Check the flow at the supply when the run ends. Water left in the line may drip for a while. If fresh water keeps flowing, use the agreed shutoff and call the installer.',
    ],
    technician: [
      'Match the STREGA label, generation, zone and recent contact to the installation record. Check the line for leaks and confirm the operator can isolate the supply. Keep the test clear of scheduled runs.',
      'As owner, find Valve control below the zones. If missing, check the dashboard module and STREGA registration. On the valve card select Open → Custom. Set Duration (min) within 1 to 255 minutes. Pick the shortest agreed test that allows the line to fill. Record the initial meter reading and confirm Open for the displayed duration once.',
      'Record the request time, valve report and observed start of flow separately. Check both ends of the intended line. If the request stays pending, inspect last contact before retrying.',
      'Confirm that the timer stopped supply flow. Record the final meter reading. Isolate unexpected flow and resolve any discrepancy before scheduling.',
    ],
    advisor: [
      'Agree on a test duration that allows the line to fill. Record the isolated block area, meter units and any other outlets on that meter.',
      'Ask the operator to show the correct valve and manual shutoff, then supervise a timed Open. Compare the request and observed flow times.',
      'Reconcile the change on the meter with the measured flow and actual minutes. Inspect distant emitters before accepting the zone average. Record any leak or unexpected flow after the timed close.',
    ],
    detail:
      'Cancel can withdraw a request that is still waiting to go out. It cannot shut an open valve. If the result is uncertain, keep watching the line and treat the request as still possible.',
    work: [
      [
        'No water at the far end',
        'If the meter turns and the first dripper runs, inspect the pipe and tail pressure. Sending another radio command could water the head twice without fixing the tail.',
      ],
      [
        'Reconcile the meter',
        'A steady 40 L/min for 5 minutes predicts 200 L. A meter rise of 0.15 m³ gives 150 L. Check the actual flow interval, other outlets and the rate measurement before using either figure for advice.',
      ],
    ],
    cases: [
      scenario(
        'Ask a helper to point to the supply shutoff. Take turns watching the first and last plants.',
        'Water keeps entering the wrong row. What comes first?',
        ['Wait for another report', 'Use the agreed supply shutoff', 'Send the same request again'],
        1,
        'Stop the unintended flow. Then trace the valve to the right zone before the next test.',
        'Which action can stop supply flow even if the radio is silent?',
      ),
      scenario(
        'Build a record that separates radio delivery, valve state and water movement.',
        'The valve reports open but the meter has not moved. What is proven?',
        ['The valve reported its state', 'The whole block received water', 'The meter is faulty'],
        0,
        'Check the supply, meter and line. A state report gives no measured volume.',
        'Separate the message the valve sent from the evidence you need at the pipe.',
      ),
      scenario(
        'The isolated meter rose 0.18 m³ during a six-minute run on 300 m².',
        'What gross depth does the meter support?',
        ['6 mm', '0.48 mm', '0.6 mm'],
        2,
        '180 L divided by 300 m² gives 0.6 mm gross. Estimating net depth needs an efficiency value.',
        'Convert cubic metres to litres first. Then spread that volume over the measured area.',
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
    intro:
      'The surface can look dry while soil around the roots is still damp. Check a little deeper before you start the pump.',
    steps: [
      'After a thorough wetting, let excess water drain. Check the soil by hand and write down the steady reading at root depth. This is a starting estimate of field capacity, the water the soil holds after drainage.',
      'As the bed dries, compare fresh readings with the soil around healthy roots. Ask a local advisor to help choose a refill point for this crop and growth stage. Aim to water before the plants suffer.',
      'At the agreed point, check a second spot, recent rain and the deeper probe. If the roots are dry and rain has missed the bed, use your measured run time. If rain has wetted the roots, hold off and check again later today.',
      'After the water spreads, check both depths again. If only the surface got wet, look for a blocked dripper or runoff. Write down what happened before changing the next run.',
    ],
    technician: [
      'Confirm the channel is soil water tension in kPa. Check its depth, calibration and last report. Compare a second station in the same soil before trusting a change.',
      'Record the drained reading after wetting. With the grower, compare several drying cycles against the agreed refill point, crop stage and forecast. Check actual rainfall in the bed.',
      'As owner, check Settings → Modules → Trigger-based irrigation. If available, expand Trigger-based irrigation on the zone. Choose Soil moisture SWT, then match Sensor to the cable map. If SWT 1 is at 20 cm and SWT 2 at 40 cm, choose Sensor 1 for a 20 cm decision depth.',
      'Under Threshold (kPa), choose Watering preference → Custom. For the 35 kPa example, find the input under Advanced threshold. Use only locally agreed values on a real farm. Review Duration (min) and Enabled with the operator before choosing Save schedule.',
      'For a manual run, use measured zone flow to deliver the planned depth. Verify the next shallow and deep readings. If the decision would depend on an old sample, inspect the bed now and restore reporting.',
    ],
    advisor: [
      'Map active root depth and soil layers. Estimate field capacity for each layer after free drainage. Establish a local tension versus water-content relationship or use measured water content for the deficit.',
      'Choose how much available water the crop can use before stress. Adjust that limit for growth stage, expected demand and the time needed to reach the last block.',
      'Track the deficit between readings. Add crop evapotranspiration (ET), the water lost through soil and leaves. Subtract rain retained in the root zone and net irrigation. Check against sensors after redistribution and investigate disagreement.',
      'Verify the refill rule over several cycles. Bring the next check forward in hot weather or if roots are shallow. Revisit the limit when the stage changes.',
    ],
    detail:
      'Suppose this bed’s refill point is 35 kPa. A fresh rise from 25 to 36 kPa calls for a field check. A reading of 36% is water content and uses a different scale. Never copy another bed’s number without checking the soil and crop.',
    work: [
      [
        'Check what OSI can use',
        'The daily check runs at 06:00 in the saved Gateway time zone (Settings → Time zone). With no zone saved it uses the gateway process clock. An irrigation zone’s own Timezone does not move this check. After a change, expect the next check on the old clock before the new one takes effect. At the first check on the new clock only, OSI skips a zone if its last recorded trigger was less than 12 hours ago. Conditional irrigation uses its selected times. Neither responds instantly to a rising graph. OSI excludes readings linked to its WATERMARK integration from automatic decisions. Check source eligibility in OSI. A probe brand alone cannot tell you which integration supplied the reading.',
      ],
      [
        'Estimate the deficit by layer',
        'In a uniform 300 mm root zone, field capacity of 27% by volume and a current 23% leave a 12 mm deficit (0.04 × 300). If wilting point is 12%, available storage is 45 mm. A locally chosen 30% depletion limit gives 13.5 mm. With 4 mm of crop ET and 1 mm of effective rain before the next turn, projected deficit reaches 15 mm. Plan for that turn and verify actual rain.',
      ],
    ],
    cases: [
      scenario(
        'Check two plants this morning. Decide whether to inspect again at midday or start the planned run.',
        'Rain fell overnight. Both root sites are damp and tension fell well below the refill point. What now?',
        ['Double the time', 'Water by yesterday’s reading', 'Hold off and recheck later today'],
        2,
        'The rain reached the roots. Check again as the day warms.',
        'Which observation tells you what reached the roots since yesterday?',
      ),
      scenario(
        'A probe reports every 15 minutes. Its last value was above the refill point three hours ago.',
        'What should you do before relying on that reading?',
        ['Use it as current', 'Inspect the bed and check missing reports', 'Treat the gap as 0 kPa'],
        1,
        'Conditions can change across twelve missed reports. Check the crop while tracing the gap.',
        'How many reports should have arrived in those three hours?',
      ),
      scenario(
        'A second block starts 8 mm short of field capacity. It loses 5 mm to crop ET and retains 2 mm of rain. There is no irrigation.',
        'Where is it relative to a 10 mm refill limit?',
        ['1 mm past the limit', '3 mm below the limit', 'Exactly at the limit'],
        0,
        '8 + 5 − 2 = 11 mm. Confirm the estimate in the root zone before prescribing a run.',
        'Start with the deficit. Add water lost and subtract rain retained, then compare with the limit.',
      ),
    ],
  },
  {
    titles: ['Set a watering time', 'Build and verify a valve schedule', 'Review a watering plan'],
    topic: 'Weekly schedules, one-time runs and conditional irrigation',
    group: 2,
    icon: 'clock',
    minutes: 5,
    intro:
      'Choose whether you need one extra watering or a repeat every week. Use a valve you have already watched open and stop.',
    steps: [
      'In Valve control below the zones, find the right STREGA valve and open Schedule. Check the farm clock and any watering already planned for that day.',
      'For a repeat, choose + Weekly. Select Days, Start and Duration (min). Read the end time aloud. Leave space between runs and stay within four windows per day.',
      'For a single extra run, use + One-time instead. Set Date, Time and Duration (min). Keep the gateway online. It can send the request up to 10 minutes late, but the request may expire sooner. Check its status before scheduling another run.',
      'Check the preview and choose Save. For weekly watering, look at Compiled week and wait for valve confirmation. Watch the first run. Revisit the plan after rain or a change of crop.',
    ],
    technician: [
      'Check Configure → Timezone on the zone and confirm the valve clock and farm time agree. In Valve control, open Schedule and check Compiled week. Map shared pump use across other valves.',
      'Choose + Weekly, Days, Start and Duration (min). Allow time for the line to settle. Check all selected days for overlaps and the four-window daily limit. Save.',
      'Wait for confirmation and inspect the compiled windows. A saved plan can still be waiting for the valve. If unconfirmed, check contact and reconcile the plan before making another edit.',
      'For a single exception, use + One-time with Date, Time and Duration (min). Verify gateway availability at dispatch and observe the result. Check the field again after any change.',
    ],
    advisor: [
      'Convert the net target into gross litres and minutes using the zone area, efficiency and measured flow. Check how much can enter before ponding.',
      'Inspect each valve’s Compiled week with the operator. Compare the combined demand during overlaps with available pump flow. Split or stagger applications within the daily window limit.',
      'For each proposed weekly change, specify when to reassess soil, rainfall and crop stage. Verify delivery on the first run before using the plan in a water balance.',
    ],
    detail:
      'A weekly plan can keep watering through an outage once the valve confirms it. A one-time opening relies on the gateway. Check for a pending run before adding a replacement.',
    work: [
      [
        'When a condition matters',
        'On a qualified gateway, Configure conditional irrigation lets you choose a condition, source, check times, duration and valves. Verify the policy timezone, source and limits. Review the conversion before saving. Switching clears the fixed valve program. Check the update and Next check. Pausing does not restore the old program.',
      ],
      [
        'Audit a skipped run',
        'Compare Last check with the planned time, source freshness and field observations. A dry reading between checks does not trigger an immediate run. Verify delivered water separately before crediting any irrigation.',
      ],
    ],
    cases: [
      scenario(
        'A single transplant bed needs water tomorrow only. Show the owner how to avoid repeating it next week.',
        'What sends a one-time opening request?',
        ['The gateway', 'Your phone screen', 'A second weekly plan'],
        0,
        'The gateway sends the one-time request. Leave it running and check the bed afterwards.',
        'Where does the instruction wait until its scheduled minute?',
      ),
      scenario(
        'Tuesday already has four separate weekly windows. A new crop needs a fifth turn.',
        'What fits the valve’s weekly plan?',
        ['Save all five', 'Review demand and redesign within four windows', 'Overlap two windows'],
        1,
        'Check the compiled day, keep the runs separate and confirm the revised plan.',
        'Count the separate windows the valve would need on Tuesday.',
      ),
      scenario(
        'Two valves would each draw 45 L/min from a 70 L/min pump during the same half hour.',
        'What change protects the measured application rates?',
        ['Assume equal delivery', 'Raise the estimated efficiency', 'Stagger runs and verify flow'],
        2,
        'Together the valves demand 90 L/min. Confirm each flow under the new operating conditions.',
        'Add the simultaneous flows. Compare that total with what the pump can supply.',
      ),
    ],
  },
];

// Append lessons. Their indexes identify bookmarks, progress, related topics, sources and practice tools. Reorder only the path below.
const ids = [0, 1, 2, 3, 4, 11, 5, 6, 7, 12, 13, 8, 9, 10];
const related = [
  [1, 4],
  [2, 5],
  [1, 4],
  [7, 9],
  [2, 11],
  [11, 7],
  [4, 13],
  [3, 12],
  [9, 10],
  [6, 8],
  [8, 12],
  [4, 13],
  [7, 6],
  [11, 12],
];
const glossary = [
  ['AppKey', 'Private key used when a device joins the radio network. Keep it off shared notes.', 2],
  ['DevEUI', 'A 16-character device identifier. Match it to the label before assigning a device.', 2],
  ['LoRaWAN', 'The radio network between field devices and the gateway.', 0],
  ['Concentrator', 'The gateway radio that listens for devices on several channels.', 1],
  ['Uplink', 'A message from a field device to the gateway.', 5],
  ['Zone', 'Beds you manage together, along with their sensors and valves.', 4],
  [
    'SWT · kPa',
    'Soil water tension, measured in kilopascals. On OSI a higher value means the soil holds water more tightly.',
    7,
  ],
  ['VWC · %', 'Volumetric water content. At 20%, a litre of soil contains about 200 mL of water.', 7],
  ['pF', 'A logarithmic way to express tension. OSI shows 10 kPa as pF 2 and 100 kPa as pF 3.', 7],
  ['Field capacity', 'The water left in soil once excess water drains away.', 12],
  [
    'Refill point',
    'The locally chosen point at which you plan to replace water used from the root zone.',
    12,
  ],
  ['ET', 'Evapotranspiration combines water lost by evaporation with water released by plants.', 12],
  [
    'Net depth',
    'Water available for the intended use, expressed as a layer over the irrigated area.',
    6,
  ],
  ['Infiltration', 'Water entering the soil surface. Compare rates over the same test depth.', 9],
  ['Mulch', 'A layer of material laid on the soil to protect the surface.', 8],
  ['Cover crop', 'A crop grown to protect or improve soil. Its roots also draw water.', 10],
  [
    'Pending opening',
    'The request may still reach the valve. Watch the line before retrying. Cancel cannot shut an open valve.',
    11,
  ],
  ['Weekly plan', 'Repeating watering windows stored on the valve after confirmation.', 13],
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
        'Keep power disconnected until the antenna is attached.',
      ],
      [
        'Your phone is on guest Wi-Fi. The installer can open the dashboard.',
        'Join the installer’s trusted farm network',
        'Pull out the card',
        0,
        'A guest network can isolate the phone from the gateway.',
      ],
    ],
    [
      [
        'The module reads WM1302 SPI, EU868. The site uses EU868.',
        'Select SX1302 / SX1303 and leave USB off',
        'Select SX1302 / SX1303 and enable USB',
        0,
        'The module uses the SPI connection on this HAT.',
      ],
      [
        'The local page opens on a laptop. The visible footer still cannot read the Gateway ID.',
        'Go straight to field installation',
        'Recheck the shield and channel plan',
        1,
        'A page can load with an inactive concentrator.',
      ],
    ],
    [
      [
        'You have a successful local login. What will test radio coverage?',
        'A screenshot of the dashboard',
        'Timed reports from a registered probe',
        1,
        'A screenshot might show a cached value.',
      ],
      [
        'Reports arrive every 15 minutes on the bench. At the far bed they arrive at 09:00 and 09:45 only.',
        'Sign off the same coverage',
        'Investigate two gaps at the far bed',
        1,
        'Reports due at 09:15 and 09:30 are missing.',
      ],
    ],
  ],
  11: [
    [
      [
        'East beans is ready. Nobody has checked the shutoff marked on the plan.',
        'Find it before opening',
        'Try a short opening now',
        0,
        'Even a short test can send water to the wrong bed.',
      ],
      [
        'Water starts in the next bed. The screen still says pending.',
        'Tap Cancel and walk away',
        'Isolate the supply and check the map',
        1,
        'Cancel cannot stop water already flowing.',
      ],
    ],
    [
      [
        'A test request is pending and the line is dry.',
        'Send another request',
        'Check last contact and watch the line',
        1,
        'The first request may still reach the valve.',
      ],
      [
        'The timer has elapsed. The meter is steady, with a few drops at the tail.',
        'Watch for drainage and verify the meter stays still',
        'Send a second opening to test closure',
        0,
        'Residual water can drain after shutoff. A second opening obscures the first result.',
      ],
    ],
    [
      [
        'The valve reports open for five minutes at an expected 40 L/min. The meter gains 0.15 m³.',
        'Flag a 50 L shortfall',
        'Credit the full 200 L',
        0,
        'The measured change is 150 L. Investigate the difference.',
      ],
      [
        'The same 150 L served 100 m². You have no efficiency estimate.',
        'Record 1.5 mm gross only',
        'Record 1.5 mm net',
        0,
        'Losses between the meter and roots are still unknown.',
      ],
    ],
  ],
  12: [
    [
      [
        'At dawn both probes reach the bed’s refill point. A shower has just ended.',
        'Start the pump immediately',
        'Check the soil under two plants',
        1,
        'The rain may have reached the roots since the last report.',
      ],
      [
        'By midday the roots are dry at both spots. Fresh readings still exceed the refill point. No further rain is expected.',
        'Wait until the leaves wilt',
        'Use the planned run and recheck the roots',
        1,
        'Waiting for visible stress defeats the refill plan.',
      ],
    ],
    [
      [
        'The agreed threshold is 35 kPa. A fresh channel reads 37%.',
        'Treat it as past the threshold',
        'Find the tension channel and its depth',
        1,
        'That percentage measures water content.',
      ],
      [
        'The tension source is OSI’s WATERMARK integration. It reads 38 kPa.',
        'Inspect the field and review a manual run',
        'Assume OSI will open the valve',
        0,
        'The scheduler excludes WATERMARK readings.',
      ],
    ],
    [
      [
        'A 200 mm layer is at 20% water content. Drained field capacity is 25%.',
        'Record a 10 mm deficit',
        'Record a 5 mm deficit',
        0,
        'Multiply the fractional difference by the layer thickness.',
      ],
      [
        'The refill limit is 12 mm. Until the next turn, expect 4 mm crop ET and 1 mm effective rain.',
        'Skip the next turn without checking',
        'Plan a check at the next turn',
        1,
        'Projected depletion will exceed the limit. Confirm actual rainfall.',
      ],
    ],
  ],
};

// Prompts for a supervised field demonstration. No farm data is collected.
const recordTask = 'Pair up with the farm operator. Demonstrate these tasks on site and keep a paper record of the date, block and anything still to fix.';
const handover = [
  [
    [
      4,
      'Point to the valve, the beds it serves and the supply shutoff. Show the same zone on your phone.',
    ],
    [5, 'Show a fresh reading. Find its time and check how the soil feels beside a plant.'],
    [
      11,
      'With the operator, watch a planned run. Check both ends of a row and verify that supply flow stops.',
    ],
    [12, 'Decide when to check again. Explain what you would do differently after rain.'],
  ],
  [
    [
      1,
      'Show the owner a local login, the correct time zone and a valid Gateway ID. Keep passwords off the record.',
    ],
    [
      3,
      'Match field labels, depths and channels. Record three expected and actual report times at the farthest bed.',
    ],
    [
      11,
      'Time a supervised run. Record meter readings, first and last dripper observations and the stop time.',
    ],
    [
      13,
      'Have the owner show the next planned run and its confirmation. Leave any unresolved fault with a named person and a retest date.',
    ],
  ],
  [
    [
      0,
      'Mark the least represented soil or crop stage. Name the site where you will check for early stress.',
    ],
    [
      6,
      'Reconcile a measured application with the planned net depth. State the assumed efficiency and check the lowest catches.',
    ],
    [
      12,
      'Write a refill rule with a depth, unit, threshold and review date. Test it against an observed rain event and a missing report.',
    ],
    [
      8,
      'Compare a covered bed with a matched bed. Record their starting conditions, applied depths and the result that would change your advice.',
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
function reference(i) {
  if (i !== 12) return '';
  return `<details><summary>How soil changes the refill point</summary>
    <p>Virginia Cooperative Extension gives these examples in kPa. Use them to compare soils. Choose a local trigger with your advisor for the crop, growth stage and sensor depth.</p>
    <table><caption>Typical tensions in kPa</caption><thead><tr><th scope="col">Soil</th><th scope="col">After drainage</th><th scope="col">Refill range</th></tr></thead>
    <tbody>${soilTensions
      .map(
        ([name, fc, trigger]) =>
          `<tr><th scope="row">${name}</th><td>${fc}</td><td>${trigger}</td></tr>`,
      )
      .join('')}</tbody></table>
    <p>A reading of 35 kPa could already be past the refill point on loamy sand while clay loam still has a reserve.</p>
    <a class="source" href="https://www.pubs.ext.vt.edu/content/pubs_ext_vt_edu/en/BSE/BSE-339/BSE-339.html">Virginia Tech · Table 1a ↗</a></details>`;
}

// The phone export also uses these steps for viewers that block scripting.
if (typeof module !== 'undefined' && module.exports)
  module.exports = { course, ids, levels, handover, recordTask, glossary, reference, escapeText, list };
