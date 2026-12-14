// A shared field reference, with a different problem and field task at each level.
const levels = ['Farmer', 'Technician', 'Professional'];
const groups = [
  'OSI essentials',
  'Installation & setup',
  'Irrigation basics',
  'Soil water',
  'Regenerative farming',
];
function scenario(task, question, choices, answer, reason) {
  return { task, question, choices, answer, reason };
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
      ),
      scenario(
        'Draw the LoRaWAN link and the local network link separately. Label the gateway where the links meet.',
        'New readings appear locally during an internet outage. Which link is working?',
        ['The radio link to the gateway', 'The cloud connection', 'The phone’s mobile data'],
        0,
        'A fresh field reading on the local dashboard confirms the radio path to OSI. Cloud sync can wait.',
      ),
      scenario(
        'A block spans sand and loam. Mark each soil unit and valve boundary. Sample both units before deciding whether they can share one watering plan.',
        'Three probes sit together on the loam. What would improve coverage?',
        ['Average all three', 'Increase the reporting rate', 'Include a representative sandy site'],
        2,
        'Repeated measurements on loam cannot show how the sand dries.',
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
      'Confirm the board model and fitted concentrator against the kit list. For a new image, complete the installer guide above.',
      'With the antenna attached and power on, confirm the local address and open the OSI dashboard on the operator’s phone.',
      'Record the first local login and first received sample separately. Repeat at the intended mounting position.',
    ],
    advisor: [
      'Agree with the operator on the farthest block that needs coverage and the longest acceptable gap between readings.',
      'Observe the same sensor near the gateway and at the edge of that block. Compare received times with its configured interval.',
      'Document any missed reports and the part of the block still untested. Decide whether the evidence supports handover.',
    ],
    steps: [
      'Start with a prepared OSI kit. Check for the gateway, its matching radio antenna, an OSI memory card and the supplied power adapter. For a bare board, have the installer fit the radio and prepare the card first.',
      'With power off, follow the kit diagram to seat the card and attach the antenna to its matching port. Keep the gateway dry. Connect it to your local router by Ethernet, then use the supplied power adapter.',
      'Join the same network on your phone. Ask the installer for the local address or find the gateway in the router’s device list. Open http://<gateway-ip>:1880/gui with that address in place of <gateway-ip>. Sign in with your farm account.',
      'Setting up a new farm without an account? On the gateway sign-in screen choose “No account? Register here”. Pick a username, enter and confirm a password, then choose Create Account. Sign in when the page returns.',
    ],
    setup: [
      'For a new gateway only, get the OSI factory image for the board from OSI releases. Use the rpi5 image for Pi 5 and the rpi4 image for Pi 4, 400, 3 or 2. Check the release notes for your kit.',
      'Use Raspberry Pi Imager to write the downloaded .img.gz to a blank microSD card. Confirm the target before writing. This erases the selected card. Keep any card with farm records separate.',
      'After assembly, join the OSI-OS Wi-Fi network shown in your setup instructions. Open 192.168.0.1 for initial configuration. Follow the ChirpStack guide to select the installed radio concentrator and the correct regional frequency plan, then enable it.',
      'Check the local dashboard and a fresh sensor report separately. Seeing the dashboard proves that the web interface works. The radio still needs its own test.',
    ],
    detail:
      'Use a trusted farm network. If the page will not open, check power and the Ethernet link, confirm the current address and check that the phone is on the same network. Guest Wi-Fi may keep devices apart. Use the kit instructions for enclosure, weather protection and mounting.',
    work: [
      [
        'Separate power, network and radio',
        'Work from the gateway out. Check power indicators against the kit manual. Confirm the router lists the gateway and open its local address. Only then test a known device beside the gateway. Keep the same device and reporting interval when you repeat the test outside.',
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
      ),
      scenario(
        'Record the gateway address, network name and a successful local login. Recheck from the operator’s usual phone.',
        'A wired laptop opens OSI. A phone on guest Wi-Fi cannot. Check first for…',
        ['A missing soil probe', 'An incorrect sensor type', 'Network isolation'],
        2,
        'Guest networks often block access to local devices. Confirm access on the trusted network.',
      ),
      scenario(
        'Define a handover test for a farm with unreliable internet. Include a local login and a new field reading with its time and location.',
        'Which result demonstrates local monitoring during an internet outage?',
        ['A new time-stamped local reading', 'A saved dashboard image', 'Yesterday’s cloud chart'],
        0,
        'A fresh sample shows the local path still works. A saved image can hide an outage.',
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
      'Activate the sensor according to its manual. Record which channel arrives, the unit and the time.',
    ],
    advisor: [
      'Pick one physical probe. Trace its field tag to the registered device and channel.',
      'Check the displayed units against the probe specification. Set aside any series whose identity or depth you cannot confirm.',
      'Compare a wetting event with the expected direction of change for that measurement. Record uncertainties before combining series.',
    ],
    steps: [
      'As the farm owner, open Add → Add device. On an empty dashboard you can use Add Device directly. If you have read-only access, ask the owner to do this step.',
      'Choose the exact Device Type. Under Device Name, use a spot you can find again, such as “East beans, row 4”. Copy the DevEUI, the device ID with 16 digits or letters A to F.',
      'If your setup needs an AppKey, enter the private 32-character key supplied for that device in OSI only. Select Add Device. Activate the sensor as its manual describes and check for a new report before leaving the bench.',
    ],
    detail:
      'A device can be listed before it sends data. If no report arrives after its normal interval, check the battery, activation procedure, model and label with the installer. Keep private keys out of field notes and photographs.',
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
      ),
      scenario(
        'Match the hardware model to the catalog. For a STREGA valve, also match the generation on the unit. Record the first report time for each sensor.',
        'The device appears in the list. What finishes the bench check for a sensor?',
        ['A fresh, plausible reading', 'A new zone name', 'A photograph of the box'],
        0,
        'Registration creates an entry. A fresh report checks communication and gives you a value to inspect.',
      ),
      scenario(
        'Record model, channel, unit and installed depth for every series. Distinguish an SDI-12 probe’s volumetric water content reading (%) from a tension reading (kPa).',
        'Two sensors both read 25, one in % and one in kPa. Can you pool the values?',
        ['Yes, the digits match', 'No, they measure different properties', 'Yes, if the depth matches'],
        1,
        'Water content measures how much water occupies the soil. Tension describes how tightly the soil holds it.',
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
      'Seat the probe in firm contact with soil. Record the channel map and verify the next report from that location.',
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
      'Use more than one depth to see how far wetting reaches. Where soil texture changes, check each area separately. Keep the distance from the dripper consistent when comparing sites. Check contact again if readings barely move through wetting and drying.',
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
      ),
      scenario(
        'Sketch the cable route and channel order before backfilling. Compare installed depths with the device settings in OSI.',
        'A probe sits loose in a wide hole. What comes first?',
        ['Average a week of readings', 'Change the depth label', 'Refit it for firm soil contact'],
        2,
        'An air gap separates the sensor from the soil it should measure.',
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
      'Choose + Device → Assign existing. Match the sensor and valve by label and assign each to this zone.',
      'Open Configure. Check units for area, flow and efficiency. Save, reopen and verify against your field record.',
    ],
    advisor: [
      'Measure the area actually served by the valve. Exclude paths and other blocks from the irrigated area.',
      'Compare that area with Configure → Area (m²). Find out how the irrigation efficiency estimate was obtained.',
      'Recalculate a recorded application with the measured area. Report how much the estimate changes across plausible efficiencies.',
    ],
    steps: [
      'Trace one valve to the beds it serves. As owner, choose Add → Add zone. Enter a Zone Name such as “East beans” and select Create Irrigation Zone.',
      'On that zone card, choose + Device → Assign existing. Select your unassigned sensor and choose Assign Device. Repeat for the matching registered valve. Check the names against your sketch.',
      'Open Configure on the zone card. Choose the crop and irrigation method. Check Area (m²) and Irrigation efficiency (%) with the installer. Leave unknown values for a field check. Review the saved zone before setting any watering schedule.',
    ],
    detail:
      'Use New device only for equipment you have yet to register. If a registered sensor is missing from the picker, check its current zone. Reassign only after confirming which beds depend on it. A shared pipe can limit what you can control separately.',
    work: [
      [
        'Check calibration units',
        'With only the target zone running, note the meter’s starting and ending volumes and elapsed minutes. Convert cubic metres to litres by multiplying by 1,000. Enter Flow rate (L/min) under Irrigation calibration and record the Measurement method. Reopen the zone and verify the saved values.',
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
      ),
      scenario(
        'Compare the zone card with the physical valve label. Check area in m². Under Irrigation calibration use measured zone flow in L/min when available.',
        'A registered valve is missing from Assign existing. Where do you look first?',
        ['The rainfall chart', 'The crop calendar', 'Other zone cards'],
        2,
        'A device already assigned elsewhere will not appear as unassigned. Confirm the map before moving it.',
      ),
      scenario(
        'Estimate net depth as litres × efficiency fraction ÷ irrigated m². For 12,000 L at 85% on 2,400 m², the estimate is 4.25 mm.',
        'Someone enters the whole 4,000 m² parcel instead. What depth will the same calculation give?',
        ['2.55 mm', '4.25 mm', '7.08 mm'],
        0,
        '12,000 × 0.85 ÷ 4,000 = 2.55 mm. The larger area understates depth by 40%.',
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
      'Confirm delivery at both ends of the line during the next planned run. Compare that observation with the event record.',
    ],
    advisor: [
      'Get the operator’s start and stop times, time zone and affected beds. Align those times with the raw sensor series.',
      'Bracket the first change at each depth between consecutive valid samples. Flag intervals that contain gaps.',
      'Compare those intervals with the field observations. Report where you can establish the order of responses and where you cannot.',
    ],
    steps: [
      'Open Data and find the zone and sensor. On a history card, open the chart and choose a period that includes the last watering. On desktop with Data analysis, pick the channel under Series and use Raw for individual samples.',
      'Check the most recent time against the sensor’s normal reporting interval. Look for missing reports or a calibration warning. A blank rain record leaves rainfall unknown.',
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
      ),
      scenario(
        'Compare arrival times on the bench and at the final site. If the link fails only after moving, check placement and radio coverage before changing registration.',
        'Which observation confirms delivery at the tail of a line?',
        ['A command was accepted', 'Water collected from the last dripper', 'The zone card exists'],
        1,
        'A closed supply or blocked line can leave plants dry even if a command was accepted.',
      ),
      scenario(
        'Align raw samples with the run log. Mark gaps and compare response timing across depths before summarising the day.',
        'A daily mean looks flat after a short run. What is the next check?',
        ['Inspect raw samples around the run', 'Declare a failed valve', 'Fill gaps with zero'],
        0,
        'A daily average can hide a short response. Pair time-stamped readings with a physical flow check.',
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
      ),
      scenario(
        'Read the zone meter before and after a stable ten-minute test. Record the date and which outlets were open.',
        'The meter advanced by 800 L in 10 minutes. What zone flow would you record?',
        ['8 L/min', '80 L/min', '800 L/min'],
        1,
        '800 litres divided by 10 minutes gives 80 L/min. One dripper’s rate would describe only that outlet.',
      ),
      scenario(
        'For 6 mm net over 2,400 m² at 85% efficiency, gross volume is 6 × 2,400 ÷ 0.85 ≈ 16,941 L. Use measured zone flow. Check infiltration and runoff before planning any run.',
        'At a steady 80 L/min, what total time does that volume represent?',
        ['90 minutes', '180 minutes', 'About 212 minutes'],
        2,
        '16,941 ÷ 80 ≈ 212 minutes. This is a volume estimate. Field conditions may call for split applications.',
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
      ),
      scenario(
        'Match each channel to its installed depth. Compare the time of the first response after watering at each depth.',
        'The shallow reading falls first. The deep reading has not moved yet. What can you say?',
        ['The shallow layer shows wetting', 'Water has passed all roots', 'The deep sensor is broken'],
        0,
        'A deeper response may lag. Check later reports and soil contact before diagnosing a fault.',
      ),
      scenario(
        'Keep depths separate. For two equally weighted samples from one channel, aggregate in kPa before converting to OSI’s logarithmic pF display.',
        'For 10 and 100 kPa, what is the pF of mean tension?',
        ['2.50', '3.00', 'About 2.74'],
        2,
        'The mean is 55 kPa. log₁₀(55) + 1 ≈ 2.74. Averaging the displayed pF values would give 2.50.',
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
      ),
      scenario(
        'Match probe depths and distances from drippers. Log the start date, rainfall and litres per square metre on both strips.',
        'The strips have different areas and flow rates. What should match?',
        ['Water depth applied', 'Valve minutes', 'Total litres'],
        0,
        'Compare litres per square metre with similar delivery losses. Equal run times can deliver different depths.',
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
      'Use a field infiltration ring at each spot. Follow the kit instructions to seat it without breaking the surface inside.',
      'Add the same depth of water gently to both rings. Time how long the water takes to disappear. Repeat with a second equal pour and compare the second times at several spots.',
    ],
    technician: [
      'Match the ring diameter, insertion depth and starting moisture across sites. Avoid fresh footprints. Record any surface crust.',
      'Use a measured water depth for the first pour. After it enters the soil, time a second pour of the same depth. Discard a test if water leaks around the ring.',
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
        'A 2 mm pour that enters in 10 minutes averages 12 mm/h over those ten minutes. A longer run may produce a lower rate as the soil wets. Report the test depth and time alongside the rate.',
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
      ),
      scenario(
        'Write the site ID on the timing sheet before each test.',
        'Water escapes along the ring edge. What belongs in the record?',
        ['A high infiltration rate', 'Zero minutes', 'A failed test and a repeat nearby'],
        2,
        'Water escaping past the ring makes the measured time too short.',
      ),
      scenario(
        'Compare two 2 mm pours that entered in 8 and 20 minutes.',
        'What were the average rates during those pours?',
        ['15 and 6 mm/h', '4 and 10 mm/h', '8 and 20 mm/h'],
        0,
        'Two millimetres times 60 divided by 8 or 20 gives 15 or 6 mm/h. Neither rate establishes a safe irrigation setting.',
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
      ),
      scenario(
        'Mark the day equipment passed the sensor in the field log.',
        'A probe moved during cutting. What should you verify first?',
        ['Its depth and contact', 'The colour of the chart', 'Last year’s planting date'],
        0,
        'A change of position can shift readings even when moisture has barely changed.',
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
      ),
    ],
  },
];
