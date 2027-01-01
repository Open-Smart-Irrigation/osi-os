import {Pixels, sprite} from '../core';

// A narrow wash line: two weighted pegs, a sagging cord and cloth drying in the sun.
function washLine() {
  const pixels = new Pixels([36, 24]);
  for (const x of [2, 33]) {
    pixels.rect(x, 2, 2, 19, 'J');
    pixels.line(x, 2, x, 19, 'j');
    pixels.line(x - 1, 21, x + 2, 21, 'D');
    pixels.put(x, 2, 'A');
  }
  pixels.line(3, 5, 14, 7, 'J');
  pixels.line(14, 7, 23, 7, 'J');
  pixels.line(23, 7, 33, 5, 'J');
  pixels.stamp(6, 5, ['H....H.', 'ggggggg', 'ggngggn', 'ggngggn', 'ggngggn', 'ccGcccG', 'ggngggn', '.gggggn']);
  pixels.stamp(18, 6, ['H......H..', 'cccccccccA', 'cccAcccccA', 'cccAcccccA', 'cccAcccccA', 'cccAcccccA', 'CCCDCCCCCD', 'cccAcccccA', '.AA.AAAAAA']);
  return sprite({id: 'yard.wash-line', size: pixels.size, anchor: [17, 21], rows: pixels.rows()});
}

// Woven winnowing tray propped against the seedling bench; clay pots nested beside it.
function pots() {
  const pixels = new Pixels([26, 16]);
  pixels.ellipse(9, 8, 8, 5, 'J');
  pixels.ellipse(8, 7, 7, 5, 'H');
  pixels.ellipse(8, 7, 5, 3, 'I');
  pixels.stamp(5, 5, ['.HGHG.', 'HHIHHH', 'GHHGHG', '.HHIH.']);
  pixels.stamp(14, 5, ['..CDDDD.', '.CAAAAAC', '.ADDDDEC', '..BBBBB.', '..BCCCD.', '.CAAAAAC', '.ADDDDEC', '..BBBCD.', '...CCD..']);
  return sprite({id: 'yard.pots', size: pixels.size, anchor: [12, 13], rows: pixels.rows()});
}

function hen(peck: boolean) {
  const pixels = new Pixels([16, 16]);
  pixels.stamp(1, 6, ['A..........', 'cAc........', '.ccAAA.....', '..cAAcccc..', '...ccAAcAc.', '....AAcAA..', '.....DDCD..']);
  pixels.stamp(6, 12, ['.j..j.', 'II..II']);
  if (peck) pixels.stamp(9, 9, ['.ccC.', 'AccAC', '.AcJH', '..AAH']);
  else pixels.stamp(9, 3, ['.CC..', 'CCC..', 'cAc..', 'AcJH.', 'ccCH.', 'Acc..', 'cAA..']);
  return sprite({id: 'yard.hen.' + Number(peck), size: pixels.size, anchor: [7, 13], rows: pixels.rows()});
}

function bedMarker(bed: 'A' | 'B') {
  const pixels = new Pixels([11, 14]);
  pixels.rect(4, 2, 2, 11, 'j');
  pixels.rect(1, 1, 9, 8, 'n');
  pixels.line(1, 1, 9, 1, 'O');
  pixels.line(1, 9, 9, 9, 'J');
  pixels.stamp(3, 3, bed === 'A' ? ['.cc.', 'c..c', 'cccc', 'c..c', 'c..c'] : ['ccc.', 'c..c', 'ccc.', 'c..c', 'ccc.']);
  return sprite({id: 'yard.marker.' + bed.toLowerCase(), size: pixels.size, anchor: [5, 12], rows: pixels.rows()});
}

// Short dry tussocks with nodding seed heads grow in pockets at the edge of the yard.
function seedHeads() {
  const pixels = new Pixels([16, 16]);
  pixels.stamp(1, 3, [
    '..........GH..',
    '.........GI...',
    '....GH...I....',
    '...GI....I....',
    '.G..I...I..GH.',
    '..H..I..I.GI..',
    '...I.I.I..I...',
    '....I.OI.I....',
    '...HIOOII.....',
    '..CIIOOIIC....',
  ]);
  return sprite({id: 'yard.seed-heads', size: pixels.size, anchor: [8, 12], rows: pixels.rows()});
}

// A low slatted picking table with a brass-faced scale and a shallow, cloth-lined crate.
function table(fill: number) {
  const p = new Pixels([22, 18]);
  p.rect(2, 10, 2, 6, 'J');
  p.rect(18, 10, 2, 5, 'J');
  p.stamp(0, 7, ['.GGGGGGGGGGGGGGGGGGGG.', 'GHHHHHHHHHHHHHHHHHHHHI', 'IjIIIIIIIIIIIIIIIIIIjJ', '.JJjjjjjjjjjjjjjjjjJJ.']);
  p.stamp(1, 2, ['.IIIIIIIIII.', 'IGGGGGGGGGGI', 'IJJJJJJJJJJI', 'IccGccGccGcI', 'IHHHHHHHHHHI', 'IjjjjjjjjjjI']);
  for (const [x, y] of [[3,4], [7,4], [5,2], [9,2]].slice(0, fill)) {
    p.stamp(x, y, ['.O.', 'oHr', '.rr']);
  }
  p.stamp(14, 0, ['ccccccc', '.TTTTT.', '...J...', '.nnnnn.', 'nccccTn', 'ncJJcTn', '.ncccn.', '.nnnnn.']);
  return sprite({id: 'yard.weigh.' + fill, size: p.size, anchor: [11, 14], rows: p.rows()});
}

function roadsideCounter() {
  const p = new Pixels([40, 32]);
  for (const x of [4, 34]) {
    p.rect(x, 5, 2, 26, 'J');
    p.line(x, 7, x, 29, 'C');
  }
  p.rect(1, 3, 38, 5, 'W');
  for (const x of [3, 13, 23, 33]) p.rect(x, 3, 5, 5, 'u');
  p.rect(0, 8, 40, 2, 'W');
  p.rect(3, 22, 34, 3, 'H');
  p.rect(5, 25, 30, 4, 'C');
  p.rect(6, 20, 14, 2, 'W');
  for (const x of [7, 11, 15]) p.rect(x, 18, 3, 2, 'r');
  p.rect(25, 18, 7, 4, 'n');
  p.rect(26, 19, 5, 2, 'c');
  return sprite({id: 'yard.market-counter', size: p.size, anchor: [20, 29], rows: p.rows()});
}

function marketPerson(person: 'mara' | 'deni', blink: boolean) {
  const p = new Pixels([18, 25]);
  const mara = person === 'mara';
  p.rect(5, 7, 8, 6, '4');
  p.rect(6, 7, 6, 6, '3');
  if (mara) {
    p.stamp(3, 2, ['..pppppp..', '.prrrrrpp.', 'prrrrrrrpp', '.ppprrrpp.', '..pppppp..']);
    p.rect(3, 7, 2, 6, 'p');
  } else {
    p.stamp(3, 2, ['...IIII...', '..IHHHII..', '..IHHHII..', 'IHHHHHHHHI', 'IIIIIIIIII']);
    p.rect(5, 11, 8, 2, 'k');
  }
  if (!blink) { p.put(7, 8, 'k'); p.put(10, 8, 'k'); }
  p.line(6, 14, 3, 18, '4');
  p.line(11, 14, 14, 18, '3');
  p.rect(6, 18, 2, 5, 'z');
  p.rect(10, 18, 2, 5, 'z');
  p.rect(5, 22, 3, 2, 'k');
  p.rect(10, 22, 3, 2, 'k');
  p.rect(5, 13, 8, mara ? 8 : 6, mara ? 'W' : 'n');
  p.rect(7, 14, 5, mara ? 6 : 4, mara ? 'v' : 'G');
  p.line(6, 17, 11, 17, mara ? 'u' : 'I');
  return sprite({id: `yard.${person}.${Number(blink)}`, size: p.size, anchor: [9, 23], rows: p.rows()});
}

function sewingTable() {
  const p = new Pixels([26, 18]);
  p.stamp(6, 1, ['..kkk....', '.kRRkkk..', '.k...kR..', '..R..kR..', '.kkkkkkk.']);
  p.rect(2, 6, 22, 4, 'C');
  p.rect(2, 6, 22, 1, 'A');
  p.rect(3, 10, 3, 6, 'J');
  p.rect(20, 10, 3, 6, 'J');
  p.rect(19, 16, 6, 1, 'I');
  p.rect(15, 5, 6, 2, 'u');
  p.rect(16, 7, 5, 3, 'W');
  return sprite({id: 'yard.sewing-table', size: p.size, anchor: [13, 16], rows: p.rows()});
}

export const yardSprites = [...[0, 1, 2, 3, 4].map(table), washLine(), pots(), seedHeads(), hen(false), hen(true),
  bedMarker('A'), bedMarker('B'), roadsideCounter(), sewingTable(),
  ...(['mara', 'deni'] as const).flatMap(person => [marketPerson(person, false), marketPerson(person, true)])];
