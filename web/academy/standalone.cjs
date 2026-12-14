// Build the same page as a single file for phones that cannot open sibling assets.
const { readFileSync } = require('node:fs');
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
const scripts = ['course.js', 'academy.js'];
for (const file of scripts) replaceOnce('<script defer src="' + file + '"></script>', '');
replaceOnce(
  '</body>',
  '<template id="font-license">' +
    read('font-license.txt') +
    '</template>\n<script>' +
    scripts.map((file) => read(file)).join('\n') +
    '</script>\n</body>',
);
for (const [name, mime] of [
  ['farm.svg', 'image/svg+xml'],
  ['dm-sans-latin-wght-normal.woff2', 'font/woff2'],
]) {
  const url = 'data:' + mime + ';base64,' + read(name, 'base64');
  if (!html.includes(name)) throw Error('Missing ' + name);
  html = html.replaceAll(name, url);
}
process.stdout.write(html);
