import {useState} from 'preact/hooks';
import {classifySwtWaterStatus} from '../../../react-gui/src/utils/swt';
import type {StoryBeat} from '../core/story-scenes';
import type {MorningDecision} from './water-notes';

export function StoryDialogue({beat, crate, mobile, moved, atWell, morning, reaction, transplant, deepKpa, notice, chooseWell, close}: {
  beat: StoryBeat | 'greeting'; crate: boolean; mobile: boolean; moved: boolean; atWell: boolean; morning?: MorningDecision;
  reaction?: string; transplant?: string; deepKpa?: number | null; notice?: string;
  chooseWell?(choice: 'waiting' | 'filling'): void; close(): void;
}) {
  const [soilReply, setSoilReply] = useState<'wait' | 'water'>();
  const band = classifySwtWaterStatus(deepKpa);
  const who = beat === 'scale' ? 'Deni' : 'Mara';
  const scene: Record<typeof beat, {lines: readonly string[]; reply?: string; afterReply?: string; action: string; instruction?: string}> = {
    greeting: {
      lines: [reaction ?? (atWell ? 'I’ll be here a while. This chalk’s worked right into the seam.'
        : moved ? 'I’ve got a trouser leg to finish. Tell me how the row looks when you’ve been back.'
        : 'I left the can by the tank. Put it there again when you’re done.')],
      reply: moved && !atWell && !reaction ? transplant : undefined,
      action: atWell ? 'Back to the well' : moved ? 'Back to the market' : 'Back to the plot',
    },
    tank: {
      lines: ['Come round this side. I can hold the tap or I can hold the can.'],
      action: 'To the tank',
      instruction: mobile ? 'Tap the ground to walk. Tap the tank with the can selected.'
        : 'Click the ground or use WASD to walk. Click the tank with the can selected, or face it and press Space.',
    },
    seedling: {
      lines: ['Take it along the path. I put one in by the stake after supper. Give it a drink.'],
      action: 'Along the path',
    },
    crate: {
      lines: ['I left you the row by the path. Pick the red ones. A hundred grams will give Deni something to weigh.',
        'Lift the crate from underneath. I glued that handle twice.'],
      action: 'Take the crate',
      instruction: mobile ? 'Tap a ripe plant, or sweep across a row with the basket.'
        : 'Click a ripe plant, or drag across a row with the basket.',
    },
    route: {
      lines: ['Take what you pick to Deni. The crate comes home with you.'],
      action: 'Go on',
    },
    scale: {
      lines: crate ? ['Is she still saying she fixed this?',
        'Oh, you’re holding it from underneath. That’s progress. Set it here.']
        : ['You’re on Mara’s plot. Put what you picked here. I’ll take off the weight of the basket.'],
      action: 'Put it on the scale',
    },
    'other-row': {
      lines: ['These beans were in a pair of trousers. He’ll come back for the beans before he comes back for the trousers.',
        moved ? 'I left you a gap in the second row. The new seedlings need time.'
          : 'Deni’s cleared a spot for my table. I’ll take the machine down tomorrow. There’s a gap in the second row you can use.',
        ...(reaction ? [reaction] : []),
        'Look for tomatoes turning red on the old row before you promise Deni anything. Pump into the tank while the well has water. If it runs low, take the jerrycan to the east hedge.'],
      action: 'Back to the plot',
    },
    well: {
      lines: ['I’m washing chalk out of somebody’s trousers. I’ll fill this when you’re done. How much do you need today?',
        'The book’s on the step. Write down what you put on the bed. The amount is the part you’ll forget.'],
      action: 'Back to the well',
    },
    'soil-phone': {
      lines: ['Deni put the probe by the third drip row. Show me what it says farther down when you’ve had a look.'],
      instruction: 'Raise the phone and open the tomato bed’s soil readings.',
      action: 'Raise the phone',
    },
    'soil-follow-up': {
      lines: ['I can see when the top dries. What’s it like farther down?'],
      instruction: band && deepKpa != null ? `40 cm · ${deepKpa.toFixed(1)} kPa · ${band}`
        : 'There’s no reading at 40 cm yet.',
      action: 'Back to the farm',
    },
    'morning-started': {
      lines: ['You’re early. I thought you’d still be watering.'],
      reply: 'The phone called for water at six. Here’s what happened.',
      afterReply: 'Let’s see how much got to the bed.',
      instruction: morning?.summary ?? 'The phone asked for water. Check how much reached the bed before you refill the tank.',
      action: 'Back to the market',
    },
    'morning-skipped': {
      lines: ['Did you water before you left?'],
      reply: 'The phone skipped its run. Nothing went through the valve on the morning check.',
      action: 'Back to the market',
    },
    'morning-hand': {
      lines: ['I know that mark on your sleeve. It’ll wash out.'],
      action: 'Back to the market',
    },
    repair: {
      lines: crate ? ['Hold it there. I can get a hand inside now.', 'Try the handle this time.']
        : ['I’ll put this bolt back in the tin. There’s always a handle coming loose.'],
      action: crate ? 'Try the handle' : 'Back to the market',
    },
  };
  const {lines, reply, afterReply, instruction, action} = scene[beat];
  return <section class="game-panel floating" role="dialog" aria-label={who}>
    <header><h2>{who}</h2></header>
    {lines.map(line => <p key={line}>{line}</p>)}
    {reply && <p><b>You</b> · {reply}</p>}
    {afterReply && <p>{afterReply}</p>}
    {instruction && <p>{instruction}</p>}
    {(beat === 'morning-started' || beat === 'morning-skipped') && morning?.detail &&
      <details><summary>OSI irrigation details</summary><p>{morning.detail}</p></details>}
    {notice && <p role="alert">{notice}</p>}
    {beat === 'soil-follow-up' && band && <>
      {!soilReply && <div class="panel-actions"><button autoFocus onClick={() => setSoilReply('wait')}>I’ll wait</button>
        <button onClick={() => setSoilReply('water')}>I’ll water</button></div>}
      {soilReply === 'wait' && <p>{band === 'dry' ? 'Look again when you come back from the market. I wouldn’t leave it like that till dark.'
        : 'Have another look after the sun’s been on it.'}</p>}
      {soilReply === 'water' && <p>{band === 'wet' ? 'Feel an inch down before you open the tap. It’s wet farther down already.'
        : 'Check the tank first. A wet patch on top can hide dry soil underneath.'}</p>}
    </>}
    {beat === 'well' && chooseWell ? <div class="panel-actions">
      <button autoFocus onClick={() => chooseWell('waiting')}>Mara first</button>
      <button onClick={() => chooseWell('filling')}>Fill first</button>
    </div> : (beat !== 'soil-follow-up' || !band || soilReply) && <button autoFocus onClick={close}>{action}</button>}
  </section>;
}
