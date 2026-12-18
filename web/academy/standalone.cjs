// Build the same page as a single file for phones that cannot open sibling assets.
const { readFileSync, writeFileSync } = require('node:fs');
const { join } = require('node:path');

const read = (name, encoding = 'utf8') => readFileSync(join(__dirname, name), encoding);
let html = read('index.html');
function replaceOnce(marker, content) {
  if (html.split(marker).length !== 2) throw Error('Expected one ' + marker);
  html = html.replace(marker, () => content);
}
replaceOnce(
  '<link rel="stylesheet" href="academy.css" />',
  '<style>' + read('academy.css') + '</style>',
);
// Android HTML Viewer and some file previews render HTML with scripts disabled.
const {
  course,
  ids,
  levels,
  handover,
  recordTask,
  glossary,
  reference,
  escapeText,
  list,
} = require('./course.js');
const fold = (title, body, id) =>
  `<details${id === undefined ? '' : ` id="topic-${id}"`}><summary>${escapeText(title)}</summary>${body}</details>`;
const guide = ids
  .map((id, n) => {
    const c = course[id];
    const roles = levels
      .map((role, j) =>
        fold(
          role + ' · ' + c.titles[j],
          list([c.steps, c.technician, c.advisor][j]) +
            (j
              ? fold('Review the field basics', list(c.steps)) +
                `<p>${escapeText(c.work[j - 1][1])}</p>`
              : '') +
            `<p>${escapeText(c.cases[j].task)}</p>`,
        ),
      )
      .join('');
    return fold(
      n + 1 + ' · ' + c.topic,
      (c.access ? reference(id) : '') +
      (c.setup
        ? fold(
            'Installer guide for a fresh OSI image',
            fold('Alternative kit · RAK2287 SPI', list(c.alternate)) + list(c.setup),
          )
        : '') +
        roles +
        (c.access ? '' : reference(id)) +
        `<p>${escapeText(c.detail)}</p>`,
      id,
    );
  })
  .join('');
replaceOnce(
  '<main tabindex="-1" class="wrap">',
  `<main tabindex="-1" class="wrap">
  <section class="narrow" id="field-guide">
    <h1 id="learn">Field guide</h1>
    <p>Open a topic below and pick your role. To use the interactive exercises and save progress, open this file in a browser with JavaScript turned on.</p>
    ${fold('Field glossary', `<dl>${glossary.map(([term, definition]) => `<dt>${escapeText(term)}</dt><dd>${escapeText(definition)}</dd>`).join('')}</dl>`)}
    ${guide}
    <h2>Field handover</h2>
    <p>${escapeText(recordTask)}</p>
    ${levels.map((role, j) => fold(role, `<ol>${handover[j]
      .map(([id, task]) => `<li>${escapeText(task)} <a class="source" href="#topic-${id}">${escapeText(course[id].topic)}</a></li>`)
      .join('')}</ol>`)).join('')}
  </section>`,
);
replaceOnce('<label class="switcher"', '<label hidden class="switcher"');
replaceOnce('<nav aria-label="Academy"', '<nav hidden aria-label="Academy"');
replaceOnce('<style>', '<style>[hidden]{display:none!important}#field-guide+p{display:none}');

const scripts = ['course.js', 'academy.js'];
for (const file of scripts) replaceOnce('<script defer src="' + file + '"></script>', '');
replaceOnce(
  '</body>',
  '<footer class="wrap" style="padding-bottom:110px">' +
    fold(
      'Software and font licences',
      '<pre id="academy-license" style="white-space:pre-wrap;overflow-wrap:anywhere">' +
        escapeText(read('../../LICENSE') + '\n' + read('font-license.txt')) +
        '</pre>',
    ) +
    '</footer>\n<script>"use strict";\n' +
    scripts.map((file) => read(file)).join('\n') +
    "\ndocument.querySelectorAll('header [hidden]').forEach(el => el.hidden = false);" +
    '</script>\n</body>',
);
for (const [name, mime] of [
  ['farm.svg', 'image/svg+xml'],
  ['dm-sans-latin-wght-normal.woff2', 'font/woff2'],
]) {
  const url = 'data:' + mime + ';base64,' + read(name, 'base64');
  if (!html.includes('url(' + name + ')')) throw Error('Missing ' + name);
  html = html.replaceAll('url(' + name + ')', 'url(' + url + ')');
  if (name === 'farm.svg') replaceOnce('src="farm.svg"', 'src="' + url + '"');
}
writeFileSync(1, html);
