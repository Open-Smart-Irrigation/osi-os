import {options} from 'preact';

/** Translate rendered host-element copy only. Command names, component props and replay data keep their values. */
export async function setPolish() {
  const rows = Object.entries((await import('./polish.json')).default);
  const exact = new Map(rows.filter(([key]) => !key.startsWith('~')));
  const pieces = rows.filter(([key]) => key.startsWith('~')).map(([key, value]) => [key.slice(1), value]);
  const cache = new Map<string, string>();
  function translate(text: string): string {
    const known = cache.get(text);
    if (known !== undefined) return known;
    const key = text.trim();
    const local = exact.get(key) ?? pieces.reduce((s, [from, to]) => s.split(from).join(to), key);
    const result = key ? text.replace(key, () => local) : text;
    if (cache.size > 2048) cache.clear();
    cache.set(text, result);
    return result;
  }
  document.documentElement.lang = 'pl';
  const prior = options.vnode;
  options.vnode = vnode => {
    if (typeof vnode.type === 'string') {
      const props = vnode.props as Record<string, unknown>;
      for (const key of ['aria-label', 'title']) {
        if (typeof props[key] === 'string') props[key] = translate(props[key]);
      }
      if (typeof props.children === 'string') props.children = translate(props.children);
      else if (Array.isArray(props.children)) props.children = props.children.map(value =>
        typeof value === 'string' ? translate(value) : value);
    }
    prior?.(vnode);
  };
}
