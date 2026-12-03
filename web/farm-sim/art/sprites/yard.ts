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

export const yardSprites = [...[0, 1, 2, 3, 4].map(table), washLine(), pots(), seedHeads(), hen(false), hen(true), bedMarker('A'), bedMarker('B')];
