import {sampleTime} from './field-observations';

/** Keep the app mounted in its own viewport while the outer case moves. */
export function createPhoneFrame(slot: HTMLElement, onLower: () => void, language = 'en') {
  slot.classList.add('phone-slot');
  slot.innerHTML = `
    <section class="phone-case" aria-label="Raised phone">
      <div class="phone-screen">
        <div class="phone-status">
          <span class="phone-clock" aria-label="Farm time"></span>
          <i class="phone-camera" aria-hidden="true"></i>
          <span class="phone-glyphs" aria-hidden="true"><i></i><b></b></span>
        </div>
        <div class="phone-app"></div>
        <div class="phone-notes"></div>
      </div>
      <button class="phone-home" type="button">Lower phone</button>
    </section>`;
  const device = slot.querySelector<HTMLElement>('.phone-case')!;
  const home = slot.querySelector<HTMLButtonElement>('.phone-home')!;
  if (language === 'pl') {
    home.textContent = 'Odłóż telefon';
    device.setAttribute('aria-label', 'Podniesiony telefon');
    slot.querySelector('.phone-clock')!.setAttribute('aria-label', 'Czas gospodarstwa');
  }
  home.addEventListener('click', onLower);
  const clock = slot.querySelector<HTMLElement>('.phone-clock')!;
  let minute: number | undefined;

  const observer = new ResizeObserver(([entry]) => {
    if (entry.contentRect.width && device.offsetWidth) {
      device.style.setProperty('--phone-scale', String(entry.contentRect.width / device.offsetWidth));
    }
  });
  observer.observe(slot);
  return {
    focusHome: () => home.focus({preventScroll: true}),
    app: slot.querySelector<HTMLElement>('.phone-app')!,
    notes: slot.querySelector<HTMLElement>('.phone-notes')!,
    updateClock(at: number) {
      const next = Math.floor(at / 60_000);
      if (next === minute) return;
      minute = next;
      clock.textContent = sampleTime(at);
    },
    dispose() {
      observer.disconnect();
      slot.replaceChildren();
    },
  };
}
