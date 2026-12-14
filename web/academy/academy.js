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
const ids = course.map((_, i) => i);
const validIds = (list) => ids.filter((i) => Array.isArray(list) && list.includes(i));
let level = 0,
  saved = [],
  progress = levels.map(() => []);
const warn = () =>
  (document.getElementById('notice').textContent =
    'Storage unavailable. Progress and saved articles may only last for this visit.');
try {
  const data = JSON.parse(localStorage.getItem(key) || '{}');
  if (Number.isInteger(data.level) && levels[data.level]) level = data.level;
  saved = validIds(data.saved);
  if (Array.isArray(data.progress)) progress = levels.map((_, i) => validIds(data.progress[i]));
} catch {
  warn();
}
function persist() {
  try {
    localStorage.setItem(key, JSON.stringify({ level, saved, progress }));
  } catch {
    warn();
  }
}
const done = (i) => progress[level].includes(i);
const next = () => ids.find((i) => !done(i));
const title = (i) => course[i].titles[level];
const pad = (n) => String(n).padStart(2, '0');
const back = (route, label) => `<a class="back" href="#${route}">${icon('back', 18)}${label}</a>`;
const minutes = (i) => course[i].minutes + level;
const tile = (i) => `<span class="tile tone${i % 5}">${icon(course[i].icon, 28)}</span>`;
const escapeText = (text) => text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
const list = (steps) => `<ol>${steps.map((step) => `<li>${escapeText(step)}</li>`).join('')}</ol>`;
const badge = (label) => `<span class="eyebrow">${label}</span>`;
function path() {
  const current = next();
  const n = current ?? 0;
  const count = progress[level].length;
  const percent = Math.round((count / course.length) * 100);
  return `<section class="hero">
    <div class="heroCopy">
      ${badge(`<i></i>${current === undefined ? 'Path complete' : 'Lesson ' + pad(n + 1) + ' of ' + pad(course.length)}`)}
      <h1>${current === undefined ? 'Well done, ' + levels[level].toLowerCase() + '!' : title(n)}</h1>
      <p>${current === undefined ? 'Revisit a lesson or choose another level to try a different set of field problems.' : level === 0 ? course[n].intro : course[n].cases[level].task}</p>
      <a href="#lesson/${n}" class="cta">${count === 0 ? 'Start lesson' : current === undefined ? 'Review lessons' : 'Continue learning'} ${icon('arrow')}</a>
      <span class="time">${icon('clock', 17)}${minutes(n)} min</span>
    </div>
  </section>
  <div class="layout">
    <section><div class="sectionHead"><h2>Learning path</h2><span>${count ? count + ' of ' + course.length + ' complete' : course.length + ' lessons'}</span></div>
      <div class="road">${ids
        .map(
          (i) => `<a href="#lesson/${i}" class="row ${i === current ? 'current' : ''}">
        <span class="number">${done(i) ? icon('check', 17) : pad(i + 1)}</span>
        ${tile(i)}<span class="rowText"><strong>${title(i)}</strong><small>${groups[course[i].group]} <span>·</span> ${minutes(i)} min</small></span>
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
    <div id="results">${onlySaved && !saved.length ? '<p>Bookmark a field wiki article to keep it here.</p><a class="cta" href="#wiki">Browse wiki</a>' : (onlySaved ? saved : ids).map(articleRow).join('')}</div></section>`;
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
        ...c.steps,
        ...c.technician,
        ...c.advisor,
        ...(c.setup || []),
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
    matches.map(articleRow).join('') ||
    '<p role="status">No matches. Try a shorter term or choose All.</p>';
}
const saveLabel = (i) => icon('saved', 18) + (saved.includes(i) ? 'Saved' : 'Save');
function installation(c) {
  return c.setup
    ? `<details ${level === 1 ? 'open' : ''}><summary>Installer guide for a fresh OSI image</summary>
    ${list(c.setup)}
    <a class="source" href="https://github.com/Open-Smart-Irrigation/osi-os/releases">OSI releases ↗</a> ·
    <a class="source" href="https://www.chirpstack.io/docs/chirpstack-gateway-os/getting-started.html">ChirpStack setup guide ↗</a>
  </details>`
    : '';
}
function article(i) {
  const c = course[i];
  const sources = {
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
    ${badge(groups[c.group])}<h1>${c.topic}</h1>${installation(c)}${list(c.steps)}<p>${c.detail}</p>
    ${c.cases.map((item, j) => `<h2>${levels[j]} field task</h2><p>${item.task}</p>${j ? `<details><summary>${c.work[j - 1][0]}</summary>${list(j === 1 ? c.technician : c.advisor)}<p>${c.work[j - 1][1]}</p></details>` : ''}`).join('')}
    ${sources[i] ? `<p><a class="source" href="${sources[i][0]}">${sources[i][1]} ↗</a></p>` : ''}
    <a class="cta" href="#lesson/${i}">Try this lesson ${icon('arrow')}</a>
    <h2>Related topics</h2>${articleRow((i + 1) % ids.length)}${articleRow((i + ids.length - 1) % ids.length)}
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
    ${back('learn', 'Learning path')}<br>${badge(levels[level] + ' · Lesson ' + pad(i + 1) + ' / ' + pad(course.length))}
    <h1>${title(i)}</h1><p class="intro">${level ? item.task : c.intro}</p>
    ${i === 0 ? '<img class="scene" alt="A radio gateway receiving a soil sensor report from a drip-irrigated field" src="farm.svg">' : ''}
    ${installation(c)}
    ${list([c.steps, c.technician, c.advisor][level])}
    ${level ? `<details><summary>Review the field basics</summary>${list(c.steps)}</details>` : ''}
    ${level ? `<p>${c.detail}</p>${workshop(c, level)}` : `<p class="task"><strong>In the field</strong> ${item.task}</p>`}
    ${i === 0 ? linkDemo() : i === 2 ? registerDemo() : i === 3 ? siteDemo() : i === 4 ? zoneDemo() : i === 6 ? flowLab() : i === 7 ? soilLab() : i === 9 ? infiltrationLab() : ''}
    <section class="panel quiz">${badge('Knowledge check')}<h2>${item.question}</h2>
    ${item.choices.map((choice, j) => `<button data-choice="${j}">${String.fromCharCode(65 + j)}. ${choice}</button>`).join('')}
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
      progress[level].push(i);
      persist();
    }
    main.querySelectorAll('[data-choice]').forEach((b) => (b.disabled = true));
  }
  const following = ids.find((j) => j > i && !done(j)) ?? next();
  document.getElementById('feedback').innerHTML =
    `<p><strong>${correct ? 'Correct.' : 'Try again.'}</strong> ${item.reason}</p>` +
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
    'Open Add and choose Add device. The owner can register equipment here.',
  ],
  [
    'Device Type',
    'Tektelic Kiwi Soil Sensor',
    'Match the model on the box. This example uses a soil water tension probe.',
  ],
  ['Device Name', 'East beans, row 4', 'Choose a name another person can find on the farm.'],
  [
    'DevEUI',
    'A840410000000001',
    'Match all 16 characters on the sensor. This example uses a fictional ID.',
  ],
  [
    'AppKey',
    '•••• •••• •••• ••••',
    'Use the private key supplied for this device if required. Never enter a real key in training.',
  ],
  [
    'Add Device',
    'East beans, row 4',
    'After saving in OSI, wait for a fresh reading. A device name alone cannot confirm reception.',
  ],
];
function registerDemo() {
  return `<section class="panel lab"><h2>Add a sensor in OSI</h2>
    <p>Step through an example registration. No typing or farm account needed.</p>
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
    <h2>Where would you put the probe?</h2>
    <p>Choose a site to monitor the bean row. The darker soil shows where water reached after the last run.</p>
    <div class="sites">
      <div class="pipe"></div>
      ${['Leaking joint', 'Healthy beans', 'Dry path']
        .map(
          (label, j) => `
        <button data-site="${j}" aria-pressed="false">${j === 1 ? plant() : icon(j === 0 ? 'drop' : 'layers', 36)}<span>${label}</span></button>`,
        )
        .join('')}
    </div>
    <p id="siteResult" role="status">Tap a spot to check it.</p>
  </section>`;
}

function linkDemo() {
  return `<section class="panel lab"><h2>Follow a reading</h2>
    <div class="signal">${['sensor', 'box', 'chart'].map((ic, j) => `<span>${icon(ic, 30)}${['Probe', 'Gateway', 'Dashboard'][j]}</span>`).join(icon('arrow', 16))}</div>
    <button class="cta" data-send>Send sample</button><p id="arrival" role="status">Practice only. No farm connection.</p></section>`;
}

const walkthrough = [
  [
    'Create a place for the east bean beds.',
    'Add zone',
    'Add device',
    'The sensor is already registered. It needs a zone.',
  ],
  [
    'You entered “East beans” under Zone Name. Save it.',
    'Create Irrigation Zone',
    'Cancel',
    'Cancel would discard the new name.',
  ],
  [
    'The East beans card is ready. Attach the sensor.',
    '+ Device',
    'Configure',
    'Configure changes zone settings. Look for the device control.',
  ],
  [
    'The sensor is registered and free. Which tab?',
    'Assign existing',
    'New device',
    'Use the device already in your list.',
  ],
  [
    'You selected the East beans sensor. Confirm the link.',
    'Assign Device',
    'Cancel',
    'Cancel would leave the sensor unassigned.',
  ],
];
function zoneDemo() {
  return `<section class="panel lab"><h2>Build a zone</h2><p>Practice with a registered sensor. Start in the dashboard’s Add menu.</p><div id="walk" aria-live="polite">${walk(0)}</div></section>`;
}
function walk(j) {
  if (j === walkthrough.length)
    return '<p class="task">East beans now has one sensor. Check the tag against the name on the card.</p><button data-step="0">Play again</button>';
  const [prompt, yes, no] = walkthrough[j];
  const options = [
    `<button data-step="${j + 1}">${yes}</button>`,
    `<button data-hint="${j}">${no}</button>`,
  ];
  return `<strong>${j + 1}/5 · ${prompt}</strong><div>${(j % 2 ? options : options.reverse()).join('')}</div><span id="help"></span>`;
}

function slider(id, label, min, max, value, step, unit) {
  return `<label class="slider">${label}<output for="${id}">${value} ${unit}</output>
    <input id="${id}" type="range" min="${min}" max="${max}" step="${step}" value="${value}" data-unit="${unit}"></label>`;
}
function soilLab() {
  return `<section class="panel lab"><h2>How deep will the water go?</h2>
    <p>Try to wet a 30 cm root zone. This model fills an even layer from the top. It assumes no runoff or evaporation.</p>
    <div class="soil">${plant()}<div class="wet"></div><span>30 cm roots</span></div>
    ${slider('water', 'Water entering soil', 0, 60, 15, 1, 'mm')}
    ${slider('deficit', 'Water needed per 10 cm of soil', 5, 15, 10, 1, 'mm')}
    <p id="depth" role="status"></p>
    <small>Depth (cm) = water added ÷ water needed per layer × 10. Real soil wets unevenly. Check with probes before changing irrigation.</small></section>`;
}
function infiltrationLab() {
  return `<section class="panel lab"><h2>Which patch takes in water faster?</h2>
    <p>Each ring gets 2 mm of water. On bare soil it took 12 minutes to soak in. Change the time on the covered patch until the rates match.</p>
    ${slider('infiltration', 'Covered patch', 4, 30, 16, 1, 'min')}
    <div class="rates" aria-hidden="true">Bare soil · 10 mm/h<div><i style="width:33.333%"></i></div>
    Covered soil<div><i id="coveredRate"></i></div></div>
    <p id="soak" role="status"></p>
    <small>Average rate in mm/h = 2 mm × 60 ÷ minutes. These short pours compare two patches. Check several spots before drawing a conclusion.</small></section>`;
}
function flowLab() {
  return `<section class="panel lab"><h2>From minutes to millimetres</h2>
    <p>Can you deliver an estimated 4 mm net to a 1,000 m² plot at 80% efficiency?</p>
    ${slider('rate', 'Zone flow', 10, 150, 50, 5, 'L/min')}
    ${slider('duration', 'Time', 5, 180, 30, 5, 'min')}
    <p id="volume" role="status"></p><small>Multiply flow by minutes. Multiply the litres by 0.8 and divide by 1,000 m². This example assumes steady flow.</small></section>`;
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
        ? 'You reached the roots’ lower edge.'
        : depth < 30
          ? 'The lower roots are still dry in this model.'
          : 'Water moved below the roots in this model.');
  }
  if (document.getElementById('soak')) {
    const rate = 120 / value('infiltration');
    document.getElementById('coveredRate').style.width = (rate / 30) * 100 + '%';
    document.getElementById('soak').textContent =
      'Covered soil · ' +
      Number(rate.toFixed(1)) +
      ' mm/h · ' +
      (rate === 10
        ? 'Equal rates. Both took 12 minutes.'
        : rate > 10
          ? 'Faster than the bare patch.'
          : 'Slower than the bare patch.');
  }
  if (document.getElementById('volume')) {
    const litres = value('rate') * value('duration');
    document.getElementById('volume').textContent =
      litres +
      ' L · ' +
      ((litres * 0.8) / 1000).toFixed(2) +
      ' mm net · ' +
      (litres === 5000 ? 'On target!' : litres < 5000 ? 'Below target' : 'Above target');
  }
}
function practice() {
  return `<section class="narrow"><h1>Field lab</h1><p class="intro">Practise on a sample farm. Nothing here controls real equipment.</p>
    ${[soilLab, siteDemo, registerDemo, zoneDemo, flowLab, infiltrationLab, linkDemo].map((build) => build()).join('')}</section>`;
}

let currentId, delivery;
function render() {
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
  main.focus({ preventScroll: true });
  window.scrollTo(0, 0);
}
select.onchange = () => {
  level = Number(select.value);
  persist();
  render();
};
main.oninput = ({ target }) => {
  if (target.type === 'search') search();
  if (target.type === 'range') {
    target.previousElementSibling.textContent = target.value + ' ' + target.dataset.unit;
    calculate();
  }
};
main.onclick = (event) => {
  const b = event.target.closest('button');
  if (!b) return;
  const d = b.dataset;
  if ('choice' in d) answer(b, currentId);
  if ('save' in d) {
    saved = saved.includes(currentId) ? saved.filter((i) => i !== currentId) : [...saved, currentId];
    persist();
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
    main.querySelector('[data-move="1"]').textContent =
      j === demoFrames.length - 1 ? 'Replay' : 'Next step';
  }
  if ('site' in d) {
    main.querySelectorAll('[data-site]').forEach((btn) => btn.setAttribute('aria-pressed', btn === b));
    document.getElementById('siteResult').textContent = [
      'This patch gets extra water. A probe here could miss dry soil along the rest of the row.',
      'Good spot. Check for active roots in the damp patch and test the radio link before digging.',
      'The path gets less water than the crop. A probe here could make a wet row look dry.',
    ][d.site];
  }
  if ('step' in d) {
    document.getElementById('walk').innerHTML = walk(Number(d.step));
    main.querySelector('#walk button').focus();
  }
  if ('hint' in d) document.getElementById('help').textContent = walkthrough[d.hint][3];
  if ('send' in d) {
    b.disabled = true;
    const arrival = document.getElementById('arrival');
    arrival.textContent = 'Sending 24 kPa by radio…';
    main.querySelector('.signal').classList.add('live');
    delivery = setTimeout(() => {
      arrival.textContent = 'The gateway received 24 kPa. Your dashboard can show the new reading.';
      main.querySelector('.signal').classList.remove('live');
      b.disabled = false;
    }, 1600);
  }
};
window.addEventListener('hashchange', render);
render();
