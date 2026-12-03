import type {StoryBeat} from '../core/story-scenes';
import type {MorningDecision} from './water-notes';

export function StoryDialogue({beat, crate, mobile, moved, morning, close}: {
  beat: StoryBeat; crate: boolean; mobile: boolean; moved: boolean; morning?: MorningDecision; close(): void;
}) {
  const who = beat === 'scale' ? 'Deni' : 'Mara';
  const scene: Record<StoryBeat, {lines: readonly string[]; action: string; instruction?: string}> = {
    tank: {
      lines: ['Come round this side. I can hold the tap or I can hold the can.'],
      action: 'To the tank',
      instruction: mobile ? 'Tap the ground to walk. Tap the tank with the can selected.'
        : 'Click the ground or use WASD to walk. Face the tank and press Space with the can selected.',
    },
    seedling: {
      lines: ['Take it along the path. I put one in by the stake after supper. Give it a drink.'],
      action: 'Along the path',
    },
    crate: {
      lines: ['I left you the row by the path. Pick the red ones and you’ll have something to sell today.',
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
        'Look for tomatoes turning red on the old row before you promise Deni anything. If the farm well runs low, take the jerrycan to the east hedge.'],
      action: 'Back to the plot',
    },
    well: {
      lines: ['I’m washing chalk out of somebody’s trousers. I’ll fill this when you’re done. How much do you need before morning?',
        'The book’s on the step. Write down what you put on the bed. The amount is the part you’ll forget.'],
      action: 'Back to the well',
    },
    'soil-phone': {
      lines: ['Deni put the probe by the third drip row. Show me what it says farther down when you’ve had a look.'],
      instruction: 'Raise the phone and open the tomato bed’s soil readings.',
      action: 'Raise the phone',
    },
    'morning-started': {
      lines: ['You’re early, and your sleeves are dry. Who watered?',
        'The valve did, at six. It’s on the phone.',
        'Show me how much went through, if it’s finished.'],
      instruction: morning?.detail,
      action: 'Back to the market',
    },
    'morning-skipped': {
      lines: ['Did you water before you left?', 'The valve stayed shut. Here, look.'],
      instruction: morning?.detail,
      action: 'Back to the market',
    },
    'morning-hand': {
      lines: ['I know that mark on your sleeve. It’ll wash out.'],
      action: 'Back to the market',
    },
    repair: {
      lines: crate ? ['Hold it there. I can get a hand inside now.', 'Try the handle this time.']
        : ['I put a bolt aside for that old crate. If you see it under the step, bring it over.'],
      action: crate ? 'Try the handle' : 'Back to the plot',
    },
  };
  const {lines, instruction, action} = scene[beat];
  return <section class="game-panel floating" role="dialog" aria-label={who}>
    <header><h2>{who}</h2></header>
    {lines.map(line => <p key={line}>{line}</p>)}
    {instruction && <p>{instruction}</p>}
    <button autoFocus onClick={close}>{action}</button>
  </section>;
}
