// The channel plans each tab of the radio settings page offers, from the page's
// own code. node radio_page_plans.cjs FORM.js VIEW.js prints {section: [plan]}.
// LuCI's module loader and form classes are stood in for as far as the page uses them.
const fs = require('node:fs');
const plans = {};
const anything = () => new Proxy(function () {}, { get: () => anything(), apply: () => anything() });
class Map {
    chain() {}
    section(type, name) {
        return { option: (_, field) => ({ value: (id) => { if (field === 'channel_plan') (plans[name] ??= []).push(id); } }) };
    }
    lookupOption() { return [anything()]; }
    render() {}
}
const extend = (members) => members;
const form = new Proxy({ Map }, { get: (known, name) => known[name] ?? name });
const known = { baseclass: { extend }, view: { extend }, form, uci: anything() };
function load(file) {
    const source = fs.readFileSync(file, 'utf8');
    const names = [], values = [];
    for (const [, , module, , name] of source.matchAll(/(['"])require ([\w.-]+)( as (\w+))?\1/g)) {
        if (!(module in known)) throw new Error(`${file} needs the module ${module}`);
        names.push(name ?? module.replace(/\W/g, '_'));
        values.push(known[module]);
    }
    return new Function(...names, '_', 'L', 'E', source)(...values, (text) => text, anything(), anything());
}
known['chirpstack-concentratord'] = load(process.argv[2]);
load(process.argv[3]).render();
process.stdout.write(JSON.stringify(plans));
