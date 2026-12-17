'use strict';

const paths = {
  learn: 'M2 9l10-5 10 5-10 5L2 9zm4 2v6q6 5 12 0v-6m4-2v7',
  wiki: 'M12 6Q7 3 2 5v14q5-2 10 1 5-3 10-1V5q-5-2-10 1v14',
  practice: 'M9 3h6m-5 0v7L4 20q0 1 2 1h12q2 0 2-1l-6-10V3M8 14h8',
  saved: 'M6 3h12v18l-6-4-6 4z',
  arrow: 'M4 12h16m-6-6 6 6-6 6',
  right: 'm9 6 6 6-6 6',
  back: 'M20 12H4m6-6-6 6 6 6',
  check: 'm5 12 4 4L19 6',
  clock: 'M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0M12 7v5l3 2',
  radio:
    'M10 11a2 2 0 1 0 4 0 2 2 0 1 0-4 0M8 7q-4 4 0 8m8-8q4 4 0 8M5 4q-6 7 0 14M19 4q6 7 0 14m-7-5-3 8m3-8 3 8',
  box: 'M4 12h16v8H4zM7 16h.2m3 0h.2M7 12V4m10 8V4m-7 3q2-2 4 0m-2 2h.1',
  sensor: 'M6 5h12v10H6zM9 15v6m6-6v6m-6-11h6M12 5V2',
  sprout: 'M12 21v-7Q2 15 3 6q9-1 9 8 0-11 9-11 1 9-9 10M6 21h12',
  map: 'M3 6l6-3 6 3 6-3v15l-6 3-6-3-6 3zM9 3v15m6-12v15',
  chart: 'M3 3v17h18M6 14l5-6 4 4 6-7',
  drop: 'M12 2Q5 11 5 15a7 7 0 0 0 14 0q0-4-7-13M9 15q0 2 2 3',
  layers: 'M2 8l10-5 10 5-10 5zM2 12l10 5 10-5M2 16l10 5 10-5',
  leaf: 'M20 3Q3 4 5 15q1 6 9 4 7-2 6-16M3 21l12-12',
  search: 'M17 10a7 7 0 1 1-14 0 7 7 0 1 1 14 0m-2 5 6 6',
  play: 'M7 4v16l13-8z',
};
function icon(name, size = 21) {
  return `<svg aria-hidden="true" width="${size}" height="${size}" viewBox="0 0 24 24" fill="${name === 'play' ? 'currentColor' : 'none'}" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="${paths[name]}"/></svg>`;
}

const main = document.querySelector('main');
const select = document.querySelector('select');
const key = 'osi-academy';
const number = (i) => pad(ids.indexOf(i) + 1);
const validIds = (list) => ids.filter((i) => Array.isArray(list) && list.includes(i));
let level = 0,
  saved = [],
  progress = levels.map(() => []),
  memoryOnly = false;
function warn() {
  memoryOnly = true;
  document.getElementById('notice').textContent =
    'Storage unavailable. Progress and saved articles may only last for this visit.';
}
function readState() {
  if (!memoryOnly) {
    try {
      const data = JSON.parse(localStorage.getItem(key) || '{}');
      return {
        level: Number.isInteger(data.level) && levels[data.level] ? data.level : 0,
        saved: validIds(data.saved),
        progress: levels.map((_, i) => validIds(data.progress?.[i])),
      };
    } catch {
      warn();
    }
  }
  return { level, saved, progress };
}
({ level, saved, progress } = readState());
// Apply only this tab’s action. Keep its visible role until the learner switches it.
function persist(change) {
  const state = readState();
  change(state);
  saved = state.saved;
  progress = state.progress;
  if (memoryOnly) return;
  try {
    localStorage.setItem(key, JSON.stringify(state));
  } catch {
    warn();
  }
}
const done = (i) => progress[level].includes(i);
const next = () => ids.find((i) => !done(i));
const title = (i) => course[i].titles[level];
const pad = (n) => String(n).padStart(2, '0');
const back = (route, label) => `<a class="back" href="#${route}">${icon('back', 18)}${label}</a>`;
const minutes = (i) => (i === 1 && level === 1 ? 12 : course[i].minutes + level);
const tile = (i) => `<span class="tile tone${i % 5}">${icon(course[i].icon, 28)}</span>`;
const badge = (label) => `<span class="eyebrow">${label}</span>`;
function path() {
  const current = next();
  const n = current ?? 0;
  const count = progress[level].length;
  const percent = Math.round((count / course.length) * 100);
  return `<section class="hero">
    <div class="heroCopy">
      ${badge(`<i></i>${current === undefined ? 'Path complete' : 'Lesson ' + number(n) + ' of ' + pad(course.length)}`)}
      <h1>${current === undefined ? 'Ready for field handover' : title(n)}</h1>
      <p>${current === undefined ? 'Open Practice for your four handover checks and walk through them on site with the farm operator.' : level === 0 ? course[n].intro : course[n].cases[level].task}</p>
      <a href="#${current === undefined ? 'practice' : 'lesson/' + n}" class="cta">${count === 0 ? 'Start lesson' : current === undefined ? 'Field handover' : 'Continue learning'} ${icon('arrow')}</a>
      ${current === undefined ? '' : `<span class="time">${icon('clock', 17)}${minutes(n)} min study</span>`}
    </div>
  </section>
  <div class="layout">
    <section><div class="sectionHead"><h2>Learning path</h2><span>${count ? count + ' of ' + course.length + ' complete' : course.length + ' lessons'}</span></div>
      <div class="road">${ids
        .map(
          (i) => `<a href="#lesson/${i}" class="row ${i === current ? 'current' : ''}">
        <span class="number">${done(i) ? icon('check', 17) : number(i)}</span>
        ${tile(i)}<span class="rowText"><strong>${title(i)}</strong><small>${groups[course[i].group]} <span>·</span> ${minutes(i)} min study</small></span>
        <span class="go">${i === current ? icon('play', 15) : done(i) ? 'Review' : icon('right', 19)}</span></a>`,
        )
        .join('')}</div>
    </section>
    <aside><section class="panel progress"><h3>Your progress</h3>
      <div class="stat"><div class="ring" style="--progress:${percent}%"><strong data-progress>${percent}%</strong></div>
      <div><strong>${count} of ${course.length} lessons</strong><small>${levels[level]} path</small></div></div>
    </section>
    <a class="panel labCard" href="#practice">${badge(icon('practice', 17) + ' Field lab')}<h3>How deep will<br>the water go?</h3><span>Try the simulator ${icon('arrow', 17)}</span>${plant()}</a>
    <a class="panel wikiLink" href="#wiki">${icon('wiki', 25)}<div><strong>Field wiki</strong><small>Look up a topic</small></div>${icon('right')}</a>
    <p class="hint">Progress stays in this browser.</p></aside>
  </div>`;
}

function articleRow(i) {
  return `<a class="row" href="#article/${i}">${tile(i)}<span class="rowText"><strong>${course[i].topic}</strong><small>${groups[course[i].group]}</small></span>${icon('right')}</a>`;
}
function library(onlySaved) {
  return `<section class="narrow"><h1>${onlySaved ? 'Saved articles' : 'Field wiki'}</h1>
    ${
      onlySaved
        ? ''
        : `<label class="search">${icon('search')}<input type="search" placeholder="Search the wiki" aria-label="Search the field wiki"></label>
    <div class="filters">${['All', ...groups].map((g, i) => `<button data-filter="${i - 1}" aria-pressed="${!i}">${g}</button>`).join('')}</div>`
    }
    <div id="results">${onlySaved ? '' : terms()}${onlySaved && !saved.length ? '<p>Save any Field wiki article to keep it handy here.</p><a class="cta" href="#wiki">Browse Field wiki</a>' : (onlySaved ? saved : ids).map(articleRow).join('')}</div></section>`;
}
function search() {
  const query = main.querySelector('input').value.trim().toLowerCase();
  const group = Number(main.querySelector('[aria-pressed=true]').dataset.filter);
  const matches = ids.filter((i) => {
    const c = course[i];
    return (
      (group === -1 || c.group === group) &&
      [
        c.topic,
        ...glossary.filter(([, , id]) => id === i).map(([term]) => term),
        ...(i === 12 ? soilTensions.flat() : []),
        c.intro,
        ...c.steps,
        ...(c.example || []),
        ...c.technician,
        ...c.advisor,
        ...(c.setup || []),
        ...(c.alternate || []),
        ...(c.access || []).flat(2),
        c.detail,
        groups[c.group],
        ...c.titles,
        ...c.work.flat(),
        ...c.cases.map((x) => x.task),
      ]
        .join(' ')
        .toLowerCase()
        .includes(query)
    );
  });
  document.getElementById('results').innerHTML =
    terms(query, group) + matches.map(articleRow).join('') ||
    '<p role="status">No matches. Try a shorter word or switch the filter to All.</p>';
}
const saveLabel = (i) => icon('saved', 18) + (saved.includes(i) ? 'Saved' : 'Save');
function terms(query = '', group = -1) {
  const matches = glossary.filter(
    ([term, definition, i]) =>
      (group === -1 || course[i].group === group) &&
      (term + ' ' + definition).toLowerCase().includes(query),
  );
  return matches.length
    ? `<details ${query ? 'open' : ''}><summary>Field glossary (${matches.length})</summary>
    <dl>${matches.map(([term, definition, i]) => `<dt><a class="source" href="#article/${i}">${term}</a></dt><dd>${definition}</dd>`).join('')}</dl></details>`
    : '';
}

function kit() {
  return `<figure class="kit"><svg viewBox="0 0 310 190" role="img" aria-label="From the bottom up, a Pi 4B, a 40-pin adapter board and an SPI radio with antenna.">
    <g fill="none" stroke="#126650" stroke-width="2" stroke-linejoin="round">
      <path d="M26 119V55M140 119V55" stroke-dasharray="4 4"/>
      <path d="M10 133l110-16 41 18-110 18z" fill="#0e7b5e"/>
      <path d="M10 133v9l41 20 110-18v-9L51 153z" fill="#145546"/>
      <path d="M24 129v-12l84-12v12z" stroke="#19483d" fill="#deaf4a"/>
      <path d="M10 83l110-16 41 18-110 18z" fill="#31a288"/>
      <path d="M10 83v7l41 20 110-18v-7L51 103z" fill="#0a6556"/>
      <path d="M37 47l62-9 31 15-62 10z" fill="#e5c56a"/>
      <path d="M48 46l48-7 23 11-48 7z" fill="white"/>
      <path d="M114 46Q151 38 149 23h22M171 28V9" stroke-width="4" stroke-linecap="round"/>
      <path d="M134 53h44M164 85h14M164 136h14"/>
    </g>
    <g fill="#133e34" font-family="inherit" font-size="15" font-weight="700">
      <text x="187" y="23">Antenna</text><text x="187" y="57">WM1302 SPI</text>
      <text x="187" y="90">Pi HAT</text><text x="187" y="141">Pi 4B</text>
    </g></svg><figcaption>Stack order only. Unplug power first, then line up the keyed socket and both rows of pins.</figcaption></figure>`;
}

function setPracticePassed(passed) {
  const gate = main.querySelector('[data-gate]');
  if (!gate || done(currentId)) return;
  gate.hidden = passed;
  main.querySelectorAll('[data-choice]').forEach((b) => (b.disabled = !passed));
}
// Picture changes with the farmer's decision. The written prompt carries the same evidence.
function fieldPicture(id, step) {
  if (level !== 0) return '';
  if (id === 1)
    return `<figure class="kit">
    <svg viewBox="0 0 300 140" role="img" aria-label="${step ? 'The gateway connects to the farm router. The phone is on guest Wi-Fi.' : 'Gateway with a LoRa antenna and power plug still disconnected.'}">
      <g stroke="#15564a" stroke-width="3" stroke-linecap="round" stroke-linejoin="round" fill="none">
        <rect x="108" y="58" width="82" height="43" rx="8" fill="white"/>
        <circle cx="172" cy="80" r="5" fill="${step ? '#93d431' : '#d7dcd8'}"/>
        <path d="M122 77h23m-23 8h23"/>
        ${
          step
            ? `<path d="M120 58V22M108 79H74M15 77h59v22H15zM23 77V52M65 77V52"/>
          <path d="M24 40Q44 21 64 40M34 48Q44 38 54 48"/>
          <rect x="236" y="38" width="38" height="62" rx="5" fill="#fff"/>
          <path d="M247 92h16M240 22Q255 9 270 22M248 29Q255 23 262 29"/>
          <path d="M201 68l20 20m0-20-20 20" stroke="#a34817" stroke-width="4"/>`
            : `<path d="M120 58V49M37 23v55m-4 0h8v12h-8z" stroke-width="5"/>
          <path d="M288 27v28q0 24-24 24h-8M233 69h22v20h-22zM220 79h13M190 79h8"/>
          <path d="M51 85Q82 84 108 41" stroke-dasharray="4 6"/>`
        }
      </g>
      <g text-anchor="middle" font-size="15" font-weight="700" fill="#174838">
        <text x="46" y="125">${step ? 'Farm Wi-Fi' : 'Antenna'}</text>
        <text x="149" y="125">Gateway</text>
        <text x="255" y="125">${step ? 'Guest Wi-Fi' : 'Power'}</text>
      </g>
    </svg><figcaption>${step ? 'Two Wi-Fi networks in the same building can still keep devices from reaching each other.' : 'Find the LoRa port and the power socket on the kit.'}</figcaption>
  </figure>`;

  if (id === 12) {
    const values = step ? [25, 35, 36] : [25, 35];
    const points = values.map((v, n) => [44 + 99 * n, 200 - 4 * v]);
    return `<figure class="kit">
      <svg role="img" aria-label="Soil tension in kPa. ${step ? '25 yesterday, 35 at dawn and 36 at noon.' : '25 yesterday and 35 at dawn. No reading after the shower yet.'}" viewBox="0 0 300 154">
        <g fill="#174838" font-size="15" font-weight="700">
          <text x="10" y="18">Soil tension · kPa</text>
          <text x="290" y="18" text-anchor="end" fill="#87410a">Refill 35</text>
          <path d="M10 60H290" fill="none" stroke="#99551c" stroke-width="2" stroke-dasharray="5 4"/>
          <polyline points="${points.join(' ')}" fill="none" stroke="#08705a" stroke-width="4" />
          ${points.map(([x, y], n) => `<circle cx="${x}" cy="${y}" r="6" fill="#08705a"/><text x="${x}" y="${y - 12}" text-anchor="middle">${values[n]}</text>`).join('')}
          <g text-anchor="middle"><text x="44" y="142">Yesterday</text><text x="143" y="142">Dawn</text><text x="242" y="142">Noon</text></g>
          ${step ? '' : '<text x="242" y="90" text-anchor="middle">?</text>'}
        </g>
      </svg><figcaption>${step ? 'The roots are still on the dry side of this bed’s refill point.' : 'The dashed line is this bed’s refill point. What did the shower change?'}</figcaption>
    </figure>`;
  }
  if (id !== 11) return '';
  return `<figure class="kit">
    <svg role="img" aria-label="Supply branches to East beans and the next bed. ${step ? 'Flow is in the next bed.' : 'Find the shutoff before testing.'}" viewBox="0 0 300 152">
      <g font-weight="700" font-size="15" fill="#174838">
        <text x="10" y="20">Supply</text><text x="135" y="20">East beans</text>
        <text x="135" y="98">Next bed</text>
        <path d="M12 75H102V36H286M102 75V114H286" fill="none" stroke="#37594e" stroke-width="8" stroke-linejoin="round"/>
        <circle cx="50" cy="75" r="17" fill="#a14417"/><path d="M40 75H60M50 65V85" stroke="white" stroke-width="4"/>
        <text x="50" y="110" text-anchor="middle">Shutoff</text>
        ${step ? `<path d="M12 75H32M68 75H102V114H286" fill="none" stroke="#62cdf6" stroke-width="4"/>${[157, 207, 257].map((x) => `<path transform="translate(${x} 120)" fill="#00718d" d="M0 0Q-13 19 0 19Q13 19 0 0"/>`).join('')}` : ''}
      </g>
    </svg><figcaption>${step ? 'Dashboard still says Pending, but water is already flowing.' : 'Trace both lines back to the supply.'}</figcaption>
  </figure>`;
}

function drill(i, step = 0) {
  const stages = drills[i][level];
  if (step === stages.length)
    return `<section class="panel lab" data-exercise><strong tabindex="-1">Practice complete</strong><p>${['A dashboard that opens confirms the phone can reach the gateway. Look for a new sensor report to check the radio.', 'Watch the pipe and meter until you know the water has stopped.', 'Check the unit, the probe depth and when the reading arrived. Then feel the soil beside the roots.'][[1, 11, 12].indexOf(i)]}</p><button data-replay="${i}">Try again</button></section>`;
  const [prompt, a, b] = stages[step];
  return `<section class="panel lab quiz" data-exercise>${badge('Practice · ' + (step + 1) + ' of ' + stages.length)}
    ${fieldPicture(i, step)}<h2 tabindex="-1">${prompt}</h2>
    ${[a, b].map((choice, j) => `<button data-drill="${i}" data-stage="${step}" data-action="${j}">${choice}</button>`).join('')}
    <p role="status" data-coach></p></section>`;
}

function play(button) {
  const d = button.dataset;
  const panel = button.closest('[data-exercise]');
  const i = Number(d.drill ?? d.replay);
  let step = 0;
  if ('drill' in d) {
    const [, , , answer, hint] = drills[i][level][d.stage];
    if (Number(d.action) !== answer) {
      button.className = 'miss';
      panel.querySelector('[data-coach]').textContent = hint;
      return;
    }
    step = Number(d.stage) + 1;
    if (step === drills[i][level].length) setPracticePassed(true);
  }
  const fresh = document.createElement('template');
  fresh.innerHTML = drill(i, step);
  const nextPanel = fresh.content.firstElementChild;
  panel.replaceWith(nextPanel);
  nextPanel.querySelector('[tabindex]').focus();
}

function scheduleLab() {
  const brief = [
    'Add a 10-minute run every Monday.',
    'Add a weekly Monday run to deliver 800 L at 40 L/min.',
    'Add 4 mm net every Monday on 400 m² at 80% efficiency and 50 L/min.',
  ][level];
  return `<section class="panel lab plan">
    ${badge('Practice · East beans')}<h2>Fit a run into Monday</h2>
    <p>${brief} The first run is 06:00–06:30. Leave 10 minutes for the pump to rest, and finish by 07:30.</p>
    <fieldset><legend>Repeat</legend>
      <label><input type="radio" name="repeat" checked> One-time</label>
      <label><input type="radio" name="repeat" id="weekly"> Weekly</label>
    </fieldset>
    <label for="start">Start</label><input type="time" value="06:15" id="start" required>
    <label for="run">Duration (min)</label><input type="number" id="run" min="1" max="50" value="15" required>
    <div class="timeline" aria-hidden="true"><i></i><b></b></div>
    <small>06:00–07:30 · Green is booked. Gold is your run.</small>
    <p id="preview"></p>
    <button data-check-plan>Check plan</button>
    <p id="planResult" role="status"></p><small>Simulation only. Nothing here controls a real valve.</small>
  </section>`;
}
function planPreview(check = false) {
  if (!main.querySelector('.plan')) return;
  const start = document.getElementById('start');
  const duration = document.getElementById('run');
  const time = start.value.split(':').map(Number);
  const offset = time[0] * 60 + time[1] - 360;
  const length = Number(duration.value);
  const end = offset + length;
  const ok = start.validity.valid && duration.validity.valid && Number.isFinite(offset);
  const bar = main.querySelector('.timeline b');
  const left = Math.max(0, offset);
  bar.style.left = (ok ? (Math.min(90, left) / 90) * 100 : 0) + '%';
  bar.style.width = (ok ? (Math.max(0, Math.min(90, end) - left) / 90) * 100 : 0) + '%';
  const clock = (n) => pad(Math.floor(n / 60) % 24) + ':' + pad(n % 60);
  document.getElementById('preview').textContent = ok
    ? 'Proposed run · ' + start.value + '–' + clock(end + 360) + ' · ' + length + ' min'
    : 'Enter a start time and a whole number from 1 to 50 minutes for this window.';
  let feedback = '';
  if (check) {
    if (!ok)
      feedback = 'This window fits 50 minutes at most. Check the start time and enter whole minutes.';
    else if (offset < 30 && end > 0)
      feedback = 'That overlaps the 06:00–06:30 run. Leave 10 minutes after it for the pump to rest.';
    else if (offset < 40 || end > 90)
      feedback = 'Fit the whole run between 06:40 and 07:30 so the pump gets its 10-minute rest.';
    else if (!document.getElementById('weekly').checked)
      feedback = 'That would run only once. Switch Repeat to Weekly so it runs every Monday.';
    else if (length !== [10, 20, 40][level])
      feedback = [
        'Match the minutes asked for in the brief above.',
        'Divide the target litres by the flow rate in litres per minute.',
        'Multiply net mm by area in m² for net litres, divide by 0.8 for gross litres, then divide by flow in L/min.',
      ][level];
    else {
      feedback =
        'Confirmed in practice. ' +
        [
          'Monday now has two separate weekly windows.',
          '800 L ÷ 40 L/min = 20 minutes.',
          '1,600 L net needs 2,000 L gross, which takes 40 minutes at 50 L/min.',
        ][level] +
        ' On a real farm, wait for the valve to confirm the schedule.';
      setPracticePassed(true);
    }
  }
  document.getElementById('planResult').textContent = feedback;
}

function installation(c) {
  return c.setup
    ? `<details ${level === 1 ? 'open' : ''}><summary>Installer guide for a fresh OSI image</summary>
    <details><summary>Alternative kit · RAK2287 SPI</summary>${list(c.alternate)}
    <a class="source" href="https://docs.rakwireless.com/product-categories/wislink/rak2287/installation-guide/">RAK hardware photos ↗</a></details>
    ${kit()}${list(c.setup)}
    <a class="source" href="https://github.com/Open-Smart-Irrigation/osi-os#path-a--flash-the-osi-os-image">OSI first boot · Path A ↗</a> ·
    <a class="source" href="https://wiki.seeedstudio.com/WM1302_module/">Seeed assembly photos ↗</a> ·
    <a class="source" href="https://github.com/Open-Smart-Irrigation/osi-os/releases">OSI releases ↗</a> ·
    <a class="source" href="https://www.chirpstack.io/docs/chirpstack-gateway-os/getting-started.html">ChirpStack setup guide ↗</a>
  </details>`
    : '';
}
function article(i) {
  const c = course[i];
  const sources = {
    15: [
      'https://ucanr.edu/site/maintenance-microirrigation-systems/surface-drip-tubing-distribution-uniformity-measures',
      'University of California · Drip uniformity and pressure',
    ],
    16: [
      'https://www.fao.org/4/S2022E/s2022e03.htm',
      'FAO · Effective rainfall',
    ],
    17: [
      'https://crops.extension.iastate.edu/encyclopedia/methods-measuring-crop-residue',
      'Iowa State University Extension · Counting residue cover',
    ],
    2: [
      'https://tektelic.com/wp-content/uploads/TEKTELIC_KIWI_User-Guide.pdf',
      'TEKTELIC · KIWI activation, section 3.1 (PDF)',
    ],
    9: [
      'https://www.nrcs.usda.gov/sites/default/files/2022-10/Soil%20Infiltration.pdf',
      'USDA NRCS · Soil infiltration (PDF)',
    ],
    10: [
      'https://extension.umn.edu/agriculture/crop-production/cover-crops/planting-green-in-minnesota-crops',
      'University of Minnesota Extension · Planting into living cover',
    ],
    3: [
      'https://extension.umn.edu/natural-resources/conservation/agricultural-soil-and-water/irrigation/soil-moisture-sensors-for-irrigation-scheduling',
      'University of Minnesota Extension · Soil sensors',
    ],
    8: [
      'https://www.nrcs.usda.gov/sites/default/files/2025-04/Cover_Crop_Termination-FS_0.pdf',
      'USDA NRCS · Cover crop termination (PDF)',
    ],
  };
  return `<article class="narrow">
    <div class="sectionHead">${back('wiki', 'Field wiki')}<button class="save" data-save="${i}" aria-pressed="${saved.includes(i)}">${saveLabel(i)}</button></div>
    ${badge(groups[c.group])}<h1>${c.topic}</h1>${c.access ? reference(i) : ''}${installation(c)}${list(c.steps)}<p>${c.detail}</p>${c.access ? '' : reference(i)}
    ${c.cases.map((item, j) => `<h2>${levels[j]} field task</h2><p>${item.task}</p>${j ? `<details><summary>${c.work[j - 1][0]}</summary>${list(j === 1 ? c.technician : c.advisor)}<p>${c.work[j - 1][1]}</p></details>` : ''}`).join('')}
    ${i === 3 ? '<p><a class="source" href="https://www.irrometer.com/basics.html">IRROMETER · WATERMARK preparation ↗</a></p>' : ''}
    ${sources[i] ? `<p><a class="source" href="${sources[i][0]}">${sources[i][1]} ↗</a></p>` : ''}
    <a class="cta" href="#lesson/${i}">Try this lesson ${icon('arrow')}</a>
    <h2>Related topics</h2>${related[i].map(articleRow).join('')}
  </article>`;
}

function workshop(c, j) {
  const [label, explanation] = c.work[j - 1];
  return `<section class="task"><strong>${label}</strong><p>${explanation}</p></section>`;
}
function lesson(i) {
  const c = course[i],
    item = c.cases[level];
  return `<article class="narrow">
    ${back('learn', 'Learning path')}<br>${badge(levels[level] + ' · Lesson ' + number(i) + ' / ' + pad(course.length))}
    <h1>${title(i)}</h1><p class="intro">${level ? item.task : c.intro}</p>
    ${i === 0 ? '<img class="scene" alt="A radio gateway receiving a soil sensor report from a drip-irrigated field" src="farm.svg">' : ''}
    ${i === 0 ? '<a class="source" href="#article/1">Can’t find the hotspot or the Pi’s address?</a>' : ''}
    ${c.access ? reference(i) : ''}${installation(c)}
    ${list([c.steps, c.technician, c.advisor][level])}
    ${level ? `<details><summary>Review the field basics</summary>${list(c.steps)}</details>` : ''}
    <p>${c.detail}</p>${c.access ? '' : reference(i)}${level ? workshop(c, level) : `<p class="task"><strong>In the field</strong> ${item.task}</p>`}
    ${i === 0 ? linkDemo() : i === 2 ? registerDemo() : i === 3 ? siteDemo() : i === 4 ? zoneDemo() : i === 6 ? flowLab() : i === 7 ? soilLab() : i === 8 ? trialLab() : i === 9 ? infiltrationLab() : drills[i] ? drill(i) : i === 13 ? scheduleLab() : ''}
    <section class="panel quiz">${badge('Knowledge check')}<h2>${item.question}</h2>
    ${(drills[i] || i === 13) && !done(i) ? '<p data-gate>Finish the practice above to unlock this check.</p>' : ''}
    ${item.choices.map((choice, j) => `<button ${(drills[i] || i === 13) && !done(i) ? 'disabled' : ''} data-choice="${j}">${String.fromCharCode(65 + j)}. ${choice}</button>`).join('')}
    <div id="feedback" role="status"></div></section>
    <a class="back" href="#article/${i}">${icon('wiki')} ${c.topic}</a>
  </article>`;
}
function answer(button, i) {
  const item = course[i].cases[level];
  const correct = Number(button.dataset.choice) === item.answer;
  button.className = correct ? 'good' : 'miss';
  if (correct) {
    if (!done(i)) {
      persist((state) => {
        if (!state.progress[level].includes(i)) state.progress[level].push(i);
      });
    }
    main.querySelectorAll('[data-choice]').forEach((b) => (b.disabled = true));
  }
  const following = ids.slice(ids.indexOf(i) + 1).find((j) => !done(j)) ?? next();
  document.getElementById('feedback').innerHTML =
    `<p><strong>${correct ? 'Correct.' : 'Try again.'}</strong> ${correct ? item.reason : item.hint}</p>` +
    (correct
      ? `<a class="cta" data-next href="#${following === undefined ? 'learn' : 'lesson/' + following}">${following === undefined ? 'See progress' : 'Next lesson'} ${icon('arrow')}</a>`
      : '');
  if (correct) main.querySelector('[data-next]').focus();
}

function plant() {
  return `<svg class="plant" aria-hidden="true" viewBox="0 0 150 190">
    <path fill="#ba7145" d="M0 98q30-14 73-7t77-3v102H0"/>
    <path fill="#88472d" d="M0 125q60-28 150-4v69H0"/>
    <path fill="#673927" d="M0 155q49 19 150-5v40H0"/>
    <g stroke="#ffdc99" stroke-width="2" fill="none" stroke-linecap="round">
    <path d="M88 89q-11 32-34 47m29-35q8 9 23 18t14 32m-28-39-3 30-12 16m-7-35-24-3m60-1 18-4m-35 27 12 19M68 125l-2 20"/>
    </g>
    <path stroke="#1b7348" fill="none" stroke-width="5" d="M88 95q-1-37-10-54"/>
    <path fill="#288849" d="M85 72Q37 84 31 40q44-5 54 32M87 80q18-31 60-21-12 31-60 21"/>
    <path fill="#75b939" d="M80 52Q44 41 53 6q34 12 27 46M83 56q-1-40 43-43-1 35-43 43"/>
  </svg>`;
}

const demoFrames = [
  [
    'Dashboard',
    'Add → Add device',
    'Open Add and choose Add device. The farm owner registers new equipment here.',
  ],
  [
    'Device Type',
    'Tektelic Kiwi Soil Sensor',
    'Match the exact model on the box. This example uses a soil water tension probe.',
  ],
  ['Device Name', 'East beans, row 4', 'Could someone find the right row from this name alone?'],
  [
    'DevEUI',
    'A840410000000001',
    'Copy all 16 characters from the sensor label. This example uses a sample ID.',
  ],
  [
    'AppKey',
    '•••• •••• •••• ••••',
    'Enter the private key supplied for this device if your setup needs one. Never type a real key into training.',
  ],
  [
    'Add Device',
    'East beans, row 4',
    'After saving in OSI, wait for a fresh reading to arrive. Seeing the name in the list does not prove the radio works.',
  ],
];
function registerDemo() {
  return `<section class="panel lab"><h2>Add a sensor in OSI</h2>
    <p>Step through a sample registration. No typing or farm account needed.</p>
    <div class="demo" aria-live="polite">${frame(0)}</div>
    <div class="controls"><button data-move="-1" disabled>Back</button><button class="cta" data-move="1">Next step</button></div>
    </section>`;
}
function frame(j) {
  const [name, value, explanation] = demoFrames[j];
  return `<div data-frame="${j}"><div class="screen">
    ${badge('Example · ' + (j + 1) + ' of ' + demoFrames.length)}
    <strong>${name}</strong><div>${value}</div>
    </div><p>${explanation}</p></div>`;
}

function siteDemo() {
  return `<section class="panel lab">
    <h2>Where should the probe go?</h2>
    <p>Pick a spot to monitor the bean row. The darker soil shows where water reached after the last run.</p>
    <div class="sites">
      <div class="pipe"></div>
      ${['Leaking joint', 'Healthy beans', 'Dry path']
        .map(
          (label, j) => `
        <button data-site="${j}" aria-pressed="false">${j === 1 ? plant() : icon(j === 0 ? 'drop' : 'layers', 36)}<span>${label}</span></button>`,
        )
        .join('')}
    </div>
    <p id="siteResult" role="status">Tap a spot to check how well it works.</p>
  </section>`;
}

function linkDemo() {
  return `<section class="panel lab"><h2>Follow a reading</h2>
    <div class="signal">${['sensor', 'box', 'chart'].map((ic, j) => `<span>${icon(ic, 30)}${['Probe', 'Gateway', 'Dashboard'][j]}</span>`).join(icon('arrow', 16))}</div>
    <button class="cta" data-send>Send sample</button><p id="arrival" role="status">Practice only. Not connected to a farm.</p></section>`;
}

const walkthrough = [
  [
    'Create a zone for the east bean beds.',
    'Add zone',
    'Add device',
    'The sensor is already registered. First create a zone to put it in.',
  ],
  [
    'You typed “East beans” under Zone Name. Save it.',
    'Create Irrigation Zone',
    'Cancel',
    'Cancel throws away the name you typed.',
  ],
  [
    'The East beans card is ready. Attach the sensor.',
    '+ Device',
    'Configure',
    'Configure edits zone settings. Use the device button instead.',
  ],
  [
    'The sensor is already registered and free. Which tab?',
    'Assign existing',
    'New device',
    'The sensor is already in your list, so pick the existing-device tab.',
  ],
  [
    'You picked the East beans sensor. Finish linking it.',
    'Assign Device',
    'Cancel',
    'Cancel leaves the sensor unattached.',
  ],
];
function zoneDemo() {
  return `<section class="panel lab"><h2>Build a zone</h2><p>Practise with a registered sensor. Start in the dashboard’s Add menu.</p><div id="walk" aria-live="polite">${walk(0)}</div></section>`;
}
function walk(j) {
  if (j === walkthrough.length)
    return '<p class="task">East beans now has one sensor. Check the physical tag against the name on the card.</p><button data-step="0">Play again</button>';
  const [prompt, yes, no] = walkthrough[j];
  const options = [
    `<button data-step="${j + 1}">${yes}</button>`,
    `<button data-hint="${j}">${no}</button>`,
  ];
  return `<strong>${j + 1}/5 · ${prompt}</strong><div>${(j % 2 ? options : options.reverse()).join('')}</div><span id="help"></span>`;
}

function slider(id, label, min, max, value, step, unit) {
  return `<div class="slider"><label for="${id}">${label}</label><output for="${id}">${value} ${unit}</output>
    <input id="${id}" type="range" min="${min}" max="${max}" step="${step}" value="${value}" aria-valuetext="${value} ${unit}" data-unit="${unit}"></div>`;
}
function soilLab() {
  return `<section class="panel lab"><h2>How deep will the water go?</h2>
    <p>Try to wet a 30 cm root zone. This simple model fills the soil evenly from the top down, with no runoff or evaporation.</p>
    <div class="soil">${plant()}<div class="wet"></div><span>30 cm roots</span></div>
    ${slider('water', 'Water entering soil', 0, 60, 15, 1, 'mm')}
    ${slider('deficit', 'Water needed per 10 cm of soil', 5, 15, 10, 1, 'mm')}
    <p id="depth" role="status"></p>
    <small>Depth (cm) = water added ÷ water needed per 10 cm × 10. Real soil wets unevenly, so check probes and soil by hand before changing runs.</small></section>`;
}
function trialLab() {
  return `<section class="panel lab"><h2>Did the mulch slow drying?</h2>
    <p>Two bean beds got the same water on Monday, with no rain all week. On Friday the mulched bed reads 32 kPa and the bare bed reads 38 kPa. Check how wet each bed was on Monday before you decide.</p>
    <div class="filters">
      <button data-trial="0" aria-pressed="true">Friday</button>
      <button data-trial="1" aria-pressed="false">Monday</button>
      <button data-trial="2" aria-pressed="false">Change</button>
    </div>
    <div id="trial" role="status">${trialBars(0)}</div>
    <small>Same probe depth, soil texture, and time of day. Higher kPa means drier soil. All bars use the same 0–40 kPa scale.</small></section>`;
}
function trialBars(view) {
  const start = [16, 22],
    finish = [32, 38];
  const values = view === 0 ? finish : view === 1 ? start : finish.map((v, j) => v - start[j]);
  const notes = [
    'The mulched bed ends Friday wetter, but check Monday before giving the mulch credit.',
    'The mulched bed was already wetter on Monday. Switch to Change to compare how much each bed dried.',
    [
      'Both beds rose by 16 kPa. The difference was already there on Monday, so test another pair before changing how you water.',
      'Both beds rose by 16 kPa. Check probe depth and emitter spacing, then compare more pairs after the next run.',
      'Both shifted by 16 kPa, a 0 kPa difference in change. Equal kPa shifts can still reflect different water losses depending on where each bed sits on the retention curve, so use a local curve and replicate pairs before estimating water savings.',
    ][level],
  ];
  return `<div class="rates">${values.map((value, j) => `${j ? 'Bare' : 'Mulched'} · ${view === 2 ? '+' : ''}${value} kPa<div><i style="width:${value * 2.5}%"></i></div>`).join('')}</div><p>${notes[view]}</p>`;
}

function infiltrationLab() {
  return `<section class="panel lab"><h2>Which patch takes in water faster?</h2>
    <p>Each ring gets 25 mm of water. On bare soil it took 30 minutes to soak in. Slide the covered-patch time until both rates match.</p>
    ${slider('infiltration', 'Covered patch', 10, 90, 20, 1, 'min')}
    <div class="rates">Bare soil · 50 mm/h<div><i style="width:33.333%"></i></div>
    Covered soil<div><i id="coveredRate"></i></div></div>
    <p id="soak" role="status"></p>
    <small>Average rate (mm/h) = 25 mm × 60 ÷ minutes. Test several pairs of spots before you draw conclusions.</small></section>`;
}
function flowLab() {
  return `<section class="panel lab"><h2>From minutes to millimetres</h2>
    <p>Your plot covers 1,000 m². At 80% efficiency, how long will you need to apply 4 mm net?</p>
    ${slider('rate', 'Zone flow', 10, 150, 50, 5, 'L/min')}
    ${slider('duration', 'Time', 5, 180, 30, 5, 'min')}
    <p id="volume" role="status"></p><small>Flow × minutes = gross litres. Multiply by 0.8 and divide by 1,000 m² for net mm. Assumes steady flow.</small></section>`;
}
function calculate() {
  const value = (id) => Number(document.getElementById(id).value);
  if (document.getElementById('depth')) {
    const depth = (value('water') / value('deficit')) * 10;
    // The lower half of the illustration represents 60 cm of soil.
    main.querySelector('.wet').style.height = Math.min(50, (depth / 60) * 50) + '%';
    document.getElementById('depth').textContent =
      depth.toFixed(1) +
      ' cm · ' +
      (depth === 30
        ? 'You reached the bottom of the 30 cm root zone.'
        : depth < 30
          ? 'The deeper roots are still dry in this model.'
          : 'Water pushed past the 30 cm roots in this model.');
  }
  if (document.getElementById('soak')) {
    const rate = 1500 / value('infiltration');
    document.getElementById('coveredRate').style.width = (rate / 150) * 100 + '%';
    document.getElementById('soak').textContent =
      'Covered soil · ' +
      Number(rate.toFixed(1)) +
      ' mm/h · ' +
      (rate === 50
        ? 'Equal rates. Both took 30 minutes.'
        : rate > 50
          ? 'Soaks in faster than the bare patch.'
          : 'Soaks in slower than the bare patch.');
  }
  if (document.getElementById('volume')) {
    const litres = value('rate') * value('duration');
    document.getElementById('volume').textContent =
      litres +
      ' L · ' +
      ((litres * 0.8) / 1000).toFixed(2) +
      ' mm net · ' +
      (litres === 5000 ? 'On target.' : litres < 5000 ? 'Below target.' : 'Above target.');
  }
}
function fieldCheck() {
  return `<details ${next() === undefined ? 'open' : ''}><summary>In the field · ${levels[level]} handover</summary>
    <p>${recordTask} Use the links for a refresher.</p>
    <ol>${handover[level].map(([i, task]) => `<li>${task} <a href="#article/${i}" class="source">${course[i].topic}</a></li>`).join('')}</ol></details>`;
}
function practice() {
  return `<section class="narrow"><h1>Field lab</h1><p class="intro">Practise on a sample farm. Nothing here touches real equipment.</p>${fieldCheck()}
    ${[soilLab, siteDemo, registerDemo, zoneDemo, flowLab, infiltrationLab, trialLab, linkDemo, () => drill(1), () => drill(11), () => drill(12), scheduleLab].map((build) => build()).join('')}</section>`;
}

let currentId, delivery;
function render(focusTarget = main) {
  clearTimeout(delivery);
  let [route, id] = location.hash.slice(1).split('/');
  currentId = ids.includes(Number(id)) ? Number(id) : 0;
  const pages = {
    learn: path,
    lesson: lesson,
    wiki: () => library(false),
    saved: () => library(true),
    article: article,
    practice,
  };
  if (!Object.prototype.hasOwnProperty.call(pages, route)) route = 'learn';
  select.value = String(level);
  document.getElementById('role').textContent = levels[level];
  document.getElementById('roleIcon').innerHTML = icon(['sprout', 'box', 'learn'][level], 19);
  const active = { article: 'wiki', lesson: 'learn' }[route] || route;
  document.querySelector('nav').innerHTML = ['learn', 'practice', 'wiki', 'saved']
    .map(
      (r, i) =>
        `<a href="#${r}" ${r === active ? 'aria-current="page"' : ''}>${icon(r)}${['Learn', 'Practice', 'Wiki', 'Saved'][i]}</a>`,
    )
    .join('');
  main.innerHTML = pages[route](currentId);
  main.dataset.route = ['lesson', 'article'].includes(route) ? route + '/' + currentId : route;
  document.title = main.querySelector('h1').textContent + ' · OSI Academy';
  calculate();
  planPreview();
  focusTarget.focus({ preventScroll: true });
  window.scrollTo(0, 0);
}
select.onchange = () => {
  level = Number(select.value);
  persist((state) => (state.level = level));
  render(select);
};
main.oninput = ({ target }) => {
  if (target.closest('.plan')) {
    planPreview();
    setPracticePassed(false);
  }
  if (target.type === 'search') search();
  if (target.type === 'range') {
    const value = target.value + ' ' + target.dataset.unit;
    target.previousElementSibling.textContent = value;
    target.setAttribute('aria-valuetext', value);
    calculate();
  }
};
main.onclick = (event) => {
  const b = event.target.closest('button');
  if (!b) return;
  const d = b.dataset;
  if ('drill' in d || 'replay' in d) play(b);
  if ('checkPlan' in d) planPreview(true);
  if ('choice' in d) answer(b, currentId);
  if ('save' in d) {
    const remove = b.getAttribute('aria-pressed') === 'true';
    persist((state) => {
      if (remove) state.saved = state.saved.filter((i) => i !== currentId);
      else if (!state.saved.includes(currentId)) state.saved.push(currentId);
    });
    b.setAttribute('aria-pressed', saved.includes(currentId));
    b.innerHTML = saveLabel(currentId);
  }
  if ('filter' in d) {
    main.querySelectorAll('[data-filter]').forEach((btn) => btn.setAttribute('aria-pressed', btn === b));
    search();
  }
  if ('move' in d) {
    const j =
      (Number(main.querySelector('[data-frame]').dataset.frame) + Number(d.move)) % demoFrames.length;
    main.querySelector('.demo').innerHTML = frame(j);
    main.querySelector('[data-move="-1"]').disabled = j === 0;
    const forward = main.querySelector('[data-move="1"]');
    forward.textContent = j === demoFrames.length - 1 ? 'Replay' : 'Next step';
    if (b.disabled) forward.focus();
  }
  if ('trial' in d) {
    main.querySelectorAll('[data-trial]').forEach((btn) => btn.setAttribute('aria-pressed', btn === b));
    document.getElementById('trial').innerHTML = trialBars(Number(d.trial));
  }
  if ('site' in d) {
    main.querySelectorAll('[data-site]').forEach((btn) => btn.setAttribute('aria-pressed', btn === b));
    document.getElementById('siteResult').textContent = [
      'A leak keeps this spot wetter than the rest of the row. A probe here can hide dry soil nearby.',
      'Good spot. Check for active roots in the damp patch and test the radio link before you dig.',
      'The footpath gets less water than the crop. A probe here makes a watered row look dry.',
    ][d.site];
  }
  if ('step' in d) {
    document.getElementById('walk').innerHTML = walk(Number(d.step));
    main.querySelector('#walk button').focus();
  }
  if ('hint' in d) document.getElementById('help').textContent = walkthrough[d.hint][3];
  if ('send' in d && !b.hasAttribute('aria-disabled')) {
    b.setAttribute('aria-disabled', 'true');
    const arrival = document.getElementById('arrival');
    arrival.textContent = 'Sending 24 kPa by radio…';
    main.querySelector('.signal').classList.add('live');
    delivery = setTimeout(() => {
      arrival.textContent = 'The gateway received 24 kPa. Your dashboard can show the new reading.';
      main.querySelector('.signal').classList.remove('live');
      b.removeAttribute('aria-disabled');
    }, 1600);
  }
};
window.addEventListener('hashchange', () => render());
render();
