import type {ChoreCue} from './chore-cue';

/** Short original plucked tones. Unlock only on a player gesture, schedule only confirmed work. */
export function choreSound() {
  let context: AudioContext | undefined;
  let enabled = true;
  let note = 0;
  function unlock() {
    if (!enabled || !window.AudioContext) return;
    context ??= new AudioContext();
    if (context.state === 'suspended') void context.resume().catch(() => {});
  }
  function pluck(hz: number, end: number, delay: number, duration: number, type: OscillatorType) {
    if (!context || context.state !== 'running') return;
    const start = context.currentTime + delay;
    const voice = context.createOscillator(), envelope = context.createGain();
    voice.type = type;
    voice.frequency.setValueAtTime(hz, start);
    voice.frequency.exponentialRampToValueAtTime(end, start + duration);
    envelope.gain.setValueAtTime(0.0001, start);
    envelope.gain.exponentialRampToValueAtTime(.065, start + .008);
    envelope.gain.exponentialRampToValueAtTime(.0001, start + duration);
    voice.connect(envelope).connect(context.destination);
    voice.start(start);
    voice.stop(start + duration);
    voice.onended = () => { voice.disconnect(); envelope.disconnect(); };
  }
  return {
    unlock,
    get enabled() { return enabled; },
    toggle() { enabled = !enabled; if (enabled) unlock(); },
    play(kind: ChoreCue['kind'], filled: boolean) {
      if (!enabled) return;
      if (kind === 'harvest') {
        const hz = [392, 440, 523, 587][note++ % 4];
        pluck(hz, hz * .9, 0, .11, 'triangle');
        if (filled) { pluck(659, 659, .09, .16, 'sine'); pluck(784, 784, .20, .28, 'sine'); }
      } else if (kind === 'pour') {
        pluck(870, 430, 0, .10, 'sine'); pluck(680, 320, .085, .13, 'sine');
      } else pluck(kind === 'pump' ? 140 : 195, 70, 0, .10, 'triangle');
    },
  };
}
