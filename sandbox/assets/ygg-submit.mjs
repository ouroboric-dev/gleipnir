#!/opt/ygg/bin/node
// ygg-submit: the stdio MCP server through which a session hands back its typed output (change typed-boundaries,
// design section 3). The agent CLI starts it as a child process inside the work container, with the agent's own
// rights and no network. It offers two tools:
//   submit  {output: object (or a string holding one)} | {file: string}  checks the output against $YGG_OUTPUT_CONTRACT: "accepted", or the errors
//   check   {file: string}                     checks a draft under out/ the same way
// It writes nothing, ever: Odin takes the document from the session's tool call and validates it again, so this
// tool only helps the model repair in-session and is never trusted. The file form reads a regular file under the
// session's working directory's out/ and nothing else.
//
// Layout in the image: /opt/ygg/bin/ygg-submit (this file), /opt/ygg/lib/ygg-submit/node_modules/ajv, /opt/ygg/schemas
// (the contracts' schemas, and prototype-vocabulary.json: gungnir's prototype lists, generated from its schema package).
import fs from 'node:fs';
import path from 'node:path';
import readline from 'node:readline';
import { fileURLToPath, pathToFileURL } from 'node:url';

const PROTOCOL = '2025-06-18';
const MAX_FILE = 4 * 1024 * 1024;
const MAX_ERRORS = 50;
const SCHEMA_BASE = 'https://github.com/ouroboric-dev/gungnir/schema/';
const here = path.dirname(fileURLToPath(import.meta.url));

// The contracts a session can submit and their schema files: gungnir's schema.Contracts(), each by its exact id (a
// test keeps the two equal). Another version, or a schema that is no contract, is refused.
const CONTRACTS = {
  'ygg.design/v1': 'design.schema.json',
  'ygg.spec/v1': 'spec.schema.json',
  'ygg.conformance/v1': 'conformance.schema.json',
  'ygg.plan/v1': 'plan.schema.json',
  'ygg.reuse-review/v1': 'reuse-review.schema.json',
  'ygg.review/v1': 'review.schema.json',
  'ygg.implement/v1': 'implement.schema.json',
  'ygg.check/v1': 'check.schema.json',
  'ygg.retro/v1': 'retro.schema.json',
  'ygg.ui/v1': 'ui.schema.json',
  'ygg.ui-outline/v1': 'ui-outline.schema.json',
  'ygg.ui-recipes/v1': 'ui-recipes.schema.json',
  'ygg.ui-screen/v1': 'ui-screen.schema.json',
  'ygg.ui-review/v1': 'ui-review.schema.json',
  'ygg.decisions/v1': 'decisions.schema.json',
  'ygg.judgement/v1': 'judgement.schema.json',
  'ygg.run-record/v1': 'run-record.schema.json',
};

const TOOLS = [
  {
    name: 'submit',
    description: 'Hand back your output. Give exactly one of output (the object itself) or file (a draft file under out/). ' +
      'It answers "accepted", or the errors to fix and submit again. It writes nothing.',
    inputSchema: {
      type: 'object',
      properties: {
        output: { type: 'object', description: 'The output document, inline.' },
        file: { type: 'string', description: 'A draft under out/, relative to the working directory (at most 4 MiB).' },
      },
      additionalProperties: false,
    },
  },
  {
    name: 'check',
    description: 'Check a draft of your output, a file under out/, without handing it back. It answers "accepted" or the errors. It writes nothing.',
    inputSchema: {
      type: 'object',
      properties: { file: { type: 'string', description: 'A draft under out/, relative to the working directory (at most 4 MiB).' } },
      required: ['file'],
      additionalProperties: false,
    },
  },
];

// A refusal the model can act on: it goes back as the tool's result with isError set.
class Refusal extends Error {}

let validators; // contract id -> validate function, built on first use
let vocabulary; // gungnir's prototype lists, read on first use: {elements: {name: [attributes]}, attributes, images, entities}

function vocab() {
  vocabulary ??= JSON.parse(fs.readFileSync(path.join(here, '..', 'schemas', 'prototype-vocabulary.json'), 'utf8'));
  return vocabulary;
}

async function load() {
  const mod = await import(pathToFileURL(path.join(here, '..', 'lib', 'ygg-submit', 'node_modules', 'ajv', 'dist', '2020.js')).href);
  const Ajv2020 = mod.default;
  // allErrors lists every error, as gungnir does. strict is off because the schemas' `if {required}` and `then`
  // subschemas carry no `type`, which ajv's strictTypes would refuse. Patterns run with the u flag (ajv's default
  // unicodeRegExp), and the schemas spell out their character classes because \s differs between Go and JS.
  const ajv = new Ajv2020({ allErrors: true, strict: false });
  const dir = path.join(here, '..', 'schemas');
  for (const name of fs.readdirSync(dir).filter((n) => n.endsWith('.schema.json')).sort()) {
    ajv.addSchema(JSON.parse(fs.readFileSync(path.join(dir, name), 'utf8')));
  }
  return (contract) => {
    const v = Object.hasOwn(CONTRACTS, contract) && ajv.getSchema(`${SCHEMA_BASE}${CONTRACTS[contract]}`);
    if (!v) throw new Refusal(`${contract || '(unset)'} is not a contract this session can submit`);
    return v;
  };
}

function at(p) { return p === '' ? '(document)' : p; }

function sentence(e) {
  const p = e.instancePath;
  switch (e.keyword) {
    case 'required':
      return p === '' ? `(document): the property ${e.params.missingProperty} is required` : `${p}/${esc(e.params.missingProperty)}: is required`;
    case 'additionalProperties':
      return p === '' ? `(document): the property ${e.params.additionalProperty} is not allowed` : `${p}/${esc(e.params.additionalProperty)}: is not allowed`;
    case 'enum':
      return `${at(p)}: ${e.message}: ${e.params.allowedValues.join(', ')}`;
    default:
      return `${at(p)}: ${e.message}`;
  }
}

function esc(s) { return String(s).replaceAll('~', '~0').replaceAll('/', '~1'); }

function sortedDistinct(list) {
  return [...new Set(list)].sort().slice(0, MAX_ERRORS);
}

// The rules the JSON Schema cannot say, which gungnir keeps in the Check methods of its Go types. They run only
// on a document the schema accepts.
function dupIds(list, where, what, tail = '') {
  const errors = [];
  const seen = new Set();
  (list ?? []).forEach((x, i) => {
    if (seen.has(x.id)) errors.push(`${where}/${i}/id: ${what} ${x.id} is used twice${tail}`);
    seen.add(x.id);
  });
  return errors;
}

// The UI design's rules (gungnir UI.Check): the token families of the contract, the properties that take each with
// the most tokens they take, and the functions a layout value may call.
const BASE_COMPONENTS = ['button', 'link', 'field', 'card', 'message', 'navigation', 'image', 'icon'];
const FAMILIES = {
  colour: /^--color-(bg|surface|border|text|muted|accent|accent-text|on-accent|ok|warn|crit)$/,
  font: /^--font-(wordmark|display|heading|body|ui)$/,
  weight: /^--weight-(wordmark|display|heading|body|ui)(-strong)?$/,
  text: /^--text-(small|body|h3|h2|h1|display)$/,
  leading: /^--leading-(body|heading|display)$/,
  space: /^--space-[1-9][0-9]?$/,
  radius: /^--radius-(sm|md|lg|button)$/,
  shadow: /^--shadow-(card|overlay)$/,
  duration: /^--motion-duration$/,
  easing: /^--motion-easing$/,
  target: /^--target$/,
  focusWidth: /^--focus-width$/,
  focusOffset: /^--focus-offset$/,
  focusColour: /^--focus-color$/,
};
const STYLES = {
  color: ['colour'], 'background-color': ['colour'], 'border-color': ['colour'], 'outline-color': ['colour focusColour'],
  fill: ['colour'], stroke: ['colour'], 'font-family': ['font'], 'font-weight': ['weight'], 'font-size': ['text'], 'line-height': ['leading'],
  padding: ['space', 4], 'padding-block': ['space', 2], 'padding-inline': ['space', 2], margin: ['space', 4], 'margin-block': ['space', 2],
  gap: ['space', 2], 'row-gap': ['space'], 'column-gap': ['space'], 'border-radius': ['radius', 4], 'box-shadow': ['shadow'],
  'transition-duration': ['duration'], 'transition-timing-function': ['easing'], 'min-height': ['target'], 'min-width': ['target'],
  'outline-width': ['focusWidth'], 'outline-offset': ['focusOffset'],
};
const LAYOUT_FUNCTIONS = ['repeat', 'minmax', 'calc', 'min', 'max', 'clamp', 'fit-content', ''];

// What names a path the factory keeps, as gungnir's addressRefusal does; the schema holds the character set and length.
function addressRefusal(a) {
  const route = a.split('?')[0];
  if (a.startsWith('//')) return `${a} must not start with //`;
  if (route === '/api' || route.startsWith('/api/')) return `${a} must not start with /api`;
  if (route === '/styleguide' || route === '/styleguide/') return `${a} must not be /styleguide`;
  if (route.split('/').some((x) => x === '..' || x === '.')) return `${a} holds a dot segment`;
  return '';
}

// recipeRules checks the recipes of a design as ygg.ui/v1 and ygg.ui-recipes/v1 both hold them (gungnir's
// checkRecipes): a base component made again, a component, part and state used twice, a style that is not made of
// tokens of the contract in the right family, and a layout value that is not safe to write into a style sheet. It
// adds each error to errors and returns the names of the recipes.
function recipeRules(recipes, errors) {
  const components = new Set();
  recipes.forEach((c, i) => {
    if (BASE_COMPONENTS.includes(c.name)) errors.push(`/components/${i}/name: ${c.name} is a base component; a product component takes another name`);
    if (components.has(c.name)) errors.push(`/components/${i}/name: the component ${c.name} is described twice`);
    components.add(c.name);
    const seen = new Set();
    c.parts.forEach((p, j) => {
      const at = `/components/${i}/parts/${j}`;
      if (seen.has(`${p.part} ${p.state}`)) errors.push(`${at}: ${p.part} ${p.state} is described twice`);
      seen.add(`${p.part} ${p.state}`);
      if (p.tokens.length + p.layout.length === 0) errors.push(`${at}: ${p.part} ${p.state} names no token and no layout`);
      p.tokens.forEach((s, k) => {
        const [families, most = 1] = STYLES[s.property];
        if (s.tokens.length > most) errors.push(`${at}/tokens/${k}/tokens: ${s.property} takes at most ${most} token(s)`);
        for (const t of s.tokens) {
          if (families.split(' ').some((f) => FAMILIES[f].test(t))) continue;
          if (Object.values(FAMILIES).some((re) => re.test(t))) errors.push(`${at}/tokens/${k}/tokens: ${s.property} takes another family of token, not ${t}`);
          else errors.push(`${at}/tokens/${k}/tokens: ${t} is not a token of the contract`);
        }
      });
      p.layout.forEach((l, k) => {
        if (l.value.includes('/*') || l.value.includes('*/')) errors.push(`${at}/layout/${k}/value: ${JSON.stringify(l.value)} holds a comment`);
        if (!paired(l.value)) errors.push(`${at}/layout/${k}/value: the brackets do not pair in ${JSON.stringify(l.value)}`);
        for (const m of l.value.matchAll(/([a-z-]*)\(/g)) {
          if (!LAYOUT_FUNCTIONS.includes(m[1])) errors.push(`${at}/layout/${k}/value: ${m[1]}() is not a layout function`);
        }
      });
    });
  });
  return components;
}

// paired reports whether every bracket of s closes one opened before it, and every one opened is closed.
function paired(s) {
  let open = 0;
  for (const c of s) {
    if (c === '(') open++;
    else if (c === ')' && --open < 0) return false;
  }
  return open === 0;
}

// outlineRules is gungnir's UIOutline.Check: a screen id or address used twice, an address of a path the factory keeps,
// a flow to a screen the outline lacks (#existing-<id> names one the project has), a state id used twice, a component
// listed twice or made again from a base one, and a component a screen uses that the outline does not list.
function outlineRules(d) {
  if (d.blocked) return [];
  const errors = [];
  const components = new Set();
  (d.components ?? []).forEach((c, i) => {
    if (BASE_COMPONENTS.includes(c.name)) errors.push(`/components/${i}/name: ${c.name} is a base component; a product component takes another name`);
    if (components.has(c.name)) errors.push(`/components/${i}/name: the component ${c.name} is listed twice`);
    components.add(c.name);
  });
  const screens = new Set();
  const addresses = new Set();
  (d.screens ?? []).forEach((s, i) => {
    const at = `/screens/${i}`;
    if (screens.has(s.id)) errors.push(`${at}/id: the screen id ${s.id} is used twice`);
    screens.add(s.id);
    const why = addressRefusal(s.address);
    if (why) errors.push(`${at}/address: ${why}`);
    else if (addresses.has(s.address)) errors.push(`${at}/address: the address ${s.address} is used twice`);
    addresses.add(s.address);
    for (const name of s.components) {
      if (!components.has(name)) errors.push(`${at}/components: screen ${s.id} uses ${name}, which the outline's components do not list`);
    }
    const states = new Set();
    (s.states ?? []).forEach((st, j) => {
      if (states.has(st.id)) errors.push(`${at}/states/${j}/id: the state ${st.id} of the screen ${s.id} is used twice`);
      states.add(st.id);
    });
  });
  (d.flows ?? []).forEach((f, i) => {
    for (const id of [f.from, f.to]) {
      if (!screens.has(id) && !id.startsWith('#existing-')) errors.push(`/flows/${i}: the flow names ${id}, which is no screen of the outline`);
    }
  });
  return errors;
}

// screenRules is gungnir's UIScreen.Check: a state id used twice. Whether the ids are the outline's is Odin's.
function screenRules(d) {
  if (d.blocked) return [];
  const errors = [];
  const seen = new Set();
  (d.states ?? []).forEach((st, i) => {
    if (seen.has(st.id)) errors.push(`/states/${i}/id: the state ${st.id} is used twice`);
    seen.add(st.id);
  });
  prototypeErrors(d, '', errors);
  return errors;
}

// reviewRules is the rule of gungnir's UIReview.Check that the schema does not say, in gungnir's words: a hold names at
// least one finding and a pass names none. The schema holds the rest (the screen, the decision, at most 6 findings,
// the widths, the mode, the state, and a seen, change and verify that are not blank). A blocked review is not checked.
function reviewRules(d) {
  if (d.blocked) return [];
  const findings = d.findings?.length ?? 0;
  if (d.decision === 'hold' && findings === 0) return ['/findings: a hold names at least one finding'];
  if (d.decision === 'pass' && findings > 0) return ['/findings: a pass holds no finding; what is no reason to hold goes in notes'];
  return [];
}

function uiRules(d) {
  if (d.blocked) return [];
  const errors = [];
  const components = recipeRules(d.components ?? [], errors);
  const screens = new Set();
  const addresses = new Set();
  (d.screens ?? []).forEach((s, i) => {
    const why = addressRefusal(s.address);
    if (why) errors.push(`/screens/${i}/address: ${why}`);
    else if (addresses.has(s.address)) errors.push(`/screens/${i}/address: the address ${s.address} is used twice`);
    addresses.add(s.address);
    const states = new Set();
    (s.states ?? []).forEach((st, j) => {
      if (states.has(st.id)) errors.push(`/screens/${i}/states/${j}/id: the state ${st.id} of the screen ${s.id} is used twice`);
      states.add(st.id);
    });
    if (screens.has(s.id)) errors.push(`/screens/${i}/id: the screen id ${s.id} is used twice`);
    screens.add(s.id);
    for (const name of s.product_components) {
      if (!components.has(name)) errors.push(`/screens/${i}/product_components: screen ${s.id} uses ${name}, which no recipe describes`);
    }
    prototypeErrors(s, `/screens/${i}`, errors);
  });
  (d.flows ?? []).forEach((f, i) => {
    for (const id of [f.from, f.to]) if (!screens.has(id)) errors.push(`/flows/${i}: the flow names ${id}, which is no screen`);
  });
  return errors;
}


// The prototype rules (gungnir CheckPrototype, spec §4.2), the part that needs no input from the design: the elements,
// attributes, pictures and entities come from prototype-vocabulary.json, which is generated from gungnir; what the markup
// must be, as XHTML, is read below the way gungnir's reader (Go's encoding/xml, strict, with the HTML entities) reads it.
// What needs the design is left to Odin's join, which runs the whole check: the classes of the reference's components.css,
// the parts of a recipe, a data-component that is no base component (a recipe of the design), and the screens a link may
// go to. A page this check accepts may still be refused there.
const VOID_ELEMENTS = ['br', 'hr', 'img', 'input'];
const SVG_NS = 'http://www.w3.org/2000/svg';
const XML_NS = 'http://www.w3.org/XML/1998/namespace';
const PREFIXED = /^(data|aria)-[a-z0-9-]+$/;
const FRAGMENT = /^[A-Za-z0-9_-]*$/;
const SCREEN_ID = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/;
const PROTOTYPE_NOTE = 'this check reads the markup of a prototype only: it does not know the reference\'s CSS classes, the parts of a recipe, ' +
  'the data-component of a recipe or the screens a link goes to, so the join may still refuse a prototype that passed it';

class XMLSyntaxError extends Error {}

const NAME_START = /[A-Za-z_:\u0080-\u{10FFFF}]/u;
const NAME_CHAR = /[A-Za-z0-9_:.\-\u0080-\u{10FFFF}]/u;
const XML_CHAR = /^[\t\n\r -퟿-�\u{10000}-\u{10FFFF}]*$/u;
const ENTITY = /^&(?:#x([0-9a-fA-F]+)|#([0-9]+)|([A-Za-z_:][A-Za-z0-9_:.\-]*));/;
const XML_SPACE = /[ \t\r\n]/;

// decodeText reads the entities of a run of text or of an attribute value, as Go's strict reader does, and refuses a
// character XML does not have, a lone &, an entity it does not know, and ]]>.
function decodeText(raw, entities) {
  if (!XML_CHAR.test(raw)) throw new XMLSyntaxError('invalid character in the markup');
  if (raw.includes(']]>')) throw new XMLSyntaxError('unescaped ]]> not in CDATA section');
  let out = '';
  for (let i = 0; i < raw.length; i++) {
    if (raw[i] !== '&') { out += raw[i]; continue; }
    const m = ENTITY.exec(raw.slice(i));
    if (!m) throw new XMLSyntaxError('invalid character entity (a bare & is written &amp;)');
    const [all, hex, dec, name] = m;
    if (name !== undefined) {
      if (!['lt', 'gt', 'amp', 'apos', 'quot'].includes(name) && !entities.has(name)) throw new XMLSyntaxError(`invalid character entity &${name};`);
      out += '?';
    } else {
      const n = hex !== undefined ? parseInt(hex, 16) : parseInt(dec, 10);
      const ok = n === 9 || n === 10 || n === 13 || (n >= 0x20 && n <= 0xD7FF) || (n >= 0xE000 && n <= 0xFFFD) || (n >= 0x10000 && n <= 0x10FFFF);
      if (!ok) throw new XMLSyntaxError(`invalid character entity ${all}`);
      out += String.fromCodePoint(n);
    }
    i += all.length - 1;
  }
  return out;
}

// splitName is Go's nsname: a prefix and a local name, unless the colon is first, last or not alone.
function splitName(s) {
  const i = s.indexOf(':');
  if ((s.match(/:/g) ?? []).length > 1 || i < 1 || i > s.length - 2) return { space: '', local: s };
  return { space: s.slice(0, i), local: s.slice(i + 1) };
}

// xmlTokens reads src as Go's strict XML reader does and yields {kind: 'start'|'end'|'text'|'comment'|'pi'|'directive', ...}, with the
// namespaces of the elements and attributes resolved (an element with no prefix takes the default one). It throws an
// XMLSyntaxError at the first token that is not well formed.
function* xmlTokens(src, entities) {
  let i = 0;
  const stack = []; // each open element: its name as written, and the namespaces in scope
  let scope = { '': '' };
  const readName = () => {
    const from = i;
    if (!(i < src.length && NAME_START.test(String.fromCodePoint(src.codePointAt(i))))) return '';
    while (i < src.length && NAME_CHAR.test(String.fromCodePoint(src.codePointAt(i)))) i += String.fromCodePoint(src.codePointAt(i)).length;
    return src.slice(from, i);
  };
  const skipSpace = () => { while (i < src.length && XML_SPACE.test(src[i])) i++; };
  const until = (end, what) => {
    const j = src.indexOf(end, i);
    if (j < 0) throw new XMLSyntaxError(`unexpected EOF in ${what}`);
    const body = src.slice(i, j);
    i = j + end.length;
    return body;
  };
  while (i < src.length) {
    if (src[i] !== '<') {
      const j = src.indexOf('<', i);
      const raw = src.slice(i, j < 0 ? src.length : j);
      i += raw.length;
      yield { kind: 'text', text: decodeText(raw, entities) };
      continue;
    }
    i++;
    if (src.startsWith('!--', i)) { i += 3; until('-->', 'a comment'); yield { kind: 'comment' }; continue; }
    if (src.startsWith('![CDATA[', i)) { i += 8; yield { kind: 'text', text: until(']]>', 'a CDATA section') }; continue; }
    if (src[i] === '!') { i++; until('>', 'a declaration'); yield { kind: 'directive' }; continue; }
    if (src[i] === '?') {
      i++;
      const target = readName();
      if (!target) throw new XMLSyntaxError('expected target name after <?');
      until('?>', 'a processing instruction');
      yield { kind: 'pi', target };
      continue;
    }
    if (src[i] === '/') {
      i++;
      const name = readName();
      if (!name) throw new XMLSyntaxError('expected element name after </');
      skipSpace();
      if (src[i] !== '>') throw new XMLSyntaxError('invalid characters between </' + name + ' and >');
      i++;
      const top = stack.pop();
      if (!top) throw new XMLSyntaxError(`unexpected end element </${name}>`);
      if (top.name !== name) throw new XMLSyntaxError(`element <${top.name}> closed by </${name}>`);
      scope = top.outer;
      yield { kind: 'end' };
      continue;
    }
    const written = readName();
    if (!written) throw new XMLSyntaxError('expected element name after <');
    const attrs = [];
    let selfClosing = false;
    for (;;) {
      skipSpace();
      if (i >= src.length) throw new XMLSyntaxError('unexpected EOF in an element');
      if (src[i] === '/') {
        if (src[i + 1] !== '>') throw new XMLSyntaxError('expected /> in element');
        i += 2; selfClosing = true; break;
      }
      if (src[i] === '>') { i++; break; }
      const an = readName();
      if (!an) throw new XMLSyntaxError('expected attribute name in element');
      skipSpace();
      if (src[i] !== '=') throw new XMLSyntaxError(`attribute ${an} has no value (a value is written ${an}="...")`);
      i++;
      skipSpace();
      const q = src[i];
      if (q !== '"' && q !== "'") throw new XMLSyntaxError(`attribute ${an} is not quoted`);
      i++;
      const j = src.indexOf(q, i);
      if (j < 0) throw new XMLSyntaxError('unexpected EOF in an attribute value');
      const raw = src.slice(i, j);
      if (raw.includes('<')) throw new XMLSyntaxError('unescaped < inside quoted string');
      i = j + 1;
      attrs.push({ ...splitName(an), value: decodeText(raw, entities) });
    }
    const outer = scope;
    scope = { ...scope };
    for (const a of attrs) {
      if (a.space === 'xmlns') scope[a.local] = a.value;
      if (a.space === '' && a.local === 'xmlns') scope[''] = a.value;
    }
    const space = (n, isElement) => {
      if (n.space === 'xmlns') return n.space;
      if (n.space === '' && !isElement) return '';
      if (n.space === 'xml') return XML_NS;
      if (n.space === '' && n.local === 'xmlns') return '';
      return Object.hasOwn(scope, n.space) ? scope[n.space] : n.space;
    };
    const el = splitName(written);
    const start = { kind: 'start', space: space(el, true), local: el.local, attrs: attrs.map((a) => ({ space: space(a, false), local: a.local, value: a.value })) };
    stack.push({ name: written, outer });
    yield start;
    if (selfClosing) { stack.pop(); scope = outer; yield { kind: 'end' }; }
  }
  if (stack.length > 0) throw new XMLSyntaxError(`unexpected EOF: element <${stack[stack.length - 1].name}> is not closed`);
}

// linkRefusal is the part of gungnir's link rule that needs no screen id: a link goes to a place on the page (#id) or to
// the page of a screen (<id>.html, with the shape of a screen id). Whether the screen exists is the join's.
function linkRefusal(href) {
  const hash = href.indexOf('#');
  const file = hash < 0 ? href : href.slice(0, hash);
  if (hash >= 0 && !FRAGMENT.test(href.slice(hash + 1))) return true;
  if (file === '') return hash < 0;
  return !(file.endsWith('.html') && SCREEN_ID.test(file.slice(0, -5)));
}

// checkPrototype reads the body of a page and returns the problems it finds and the names its data-component attributes
// give. After a markup error it stops, as gungnir does, and says so: `shown` is then incomplete.
function checkPrototype(body) {
  const v = vocab();
  const problems = [];
  const add = (s) => problems.push(s);
  const shown = new Set();
  const open = [];   // the local names of the open elements, the wrapping body first
  const within = []; // for each, the data-component it is, or ''
  let closed = false;
  let complete = true;
  try {
    for (const t of xmlTokens(`<body>${body}</body>`, new Set(v.entities))) {
      switch (t.kind) {
        case 'start': {
          if (closed) throw new XMLSyntaxError('it closes the body the page puts it in');
          if (open.length === 0) { open.push('body'); within.push(''); break; }
          const name = t.local;
          const svg = name === 'svg' || name === 'path';
          if (!Object.hasOwn(v.elements, name) || (t.space !== '' && !(svg && t.space === SVG_NS))) {
            add(`<${t.space !== '' ? `${t.space}:${name}` : name}> is not an element a prototype may use`);
          }
          const parent = open[open.length - 1];
          if (VOID_ELEMENTS.includes(parent)) add(`<${parent}> holds nothing`);
          const allowed = Object.hasOwn(v.elements, name) ? v.elements[name] : [];
          within.push(attributesOf(name, allowed, t.attrs, within, add, shown, v));
          open.push(name);
          break;
        }
        case 'end':
          open.pop(); within.pop();
          if (open.length === 0) closed = true;
          break;
        case 'text':
          if (closed && t.text.trim() !== '') throw new XMLSyntaxError('it closes the body the page puts it in');
          if (open.length > 0 && VOID_ELEMENTS.includes(open[open.length - 1]) && t.text.length > 0) add(`<${open[open.length - 1]}> holds nothing`);
          break;
        case 'pi': add(`a prototype holds no processing instruction (<?${t.target})`); break;
        case 'directive': add('a prototype holds no declaration (<!...>)'); break;
        default: break; // a comment shows nothing
      }
    }
  } catch (e) {
    if (!(e instanceof XMLSyntaxError)) throw e;
    complete = false;
    add(`the markup is not well-formed XHTML (${e.message}): close every element, as <br/> and <img ... />, and quote every attribute`);
  }
  return { problems, shown, complete };
}

// attributesOf checks the attributes of one element and returns the data-component it is, or ''. within holds the
// components of the elements around it.
function attributesOf(name, allowed, attrs, within, add, shown, v) {
  let component = '';
  let part = '';
  const seen = new Set();
  for (const a of attrs) {
    if (a.local === 'xmlns' && a.space === '' && name === 'svg' && a.value === SVG_NS) continue; // HTML knows an inline svg without it
    const key = a.space !== '' ? `${a.space}:${a.local}` : a.local;
    if (seen.has(key)) { add(`<${name}> gives the attribute ${key} twice`); continue; }
    seen.add(key);
    if (!allowed.includes(key) && !v.attributes.includes(key) && !PREFIXED.test(key)) { add(`<${name}> may not have the attribute ${key}`); continue; }
    switch (key) {
      case 'href':
        if (linkRefusal(a.value)) add(`href ${JSON.stringify(a.value)}: a link goes to a place on the page (#id) or to the page of a screen (<id>.html)`);
        break;
      case 'src':
        if (!v.images.includes(a.value)) add(`src ${JSON.stringify(a.value)}: a picture is one of ${v.images.join(', ')}`);
        break;
      case 'data-component': component = a.value; break;
      case 'data-part': part = a.value; break;
      default: break;
    }
  }
  if (part === 'root') add('data-part root: the element that carries data-component is the component\'s root; never write data-part="root"');
  else if (part !== '' && !within.some((n) => n !== '' && !BASE_COMPONENTS.includes(n))) {
    add(`data-part ${part} is outside a product component: write data-part only inside an element that carries the data-component of a product component`);
  }
  if (component !== '' && !BASE_COMPONENTS.includes(component)) shown.add(component);
  return component;
}

// prototypeErrors checks the prototype of a screen and of each of its states, and that each listed product component
// is shown in the screen's own prototype (a state's prototype need not show any). at is the screen's pointer.
function prototypeErrors(screen, at, errors) {
  const main = checkPrototype(screen.prototype ?? '');
  errors.push(...main.problems.map((p) => `${at}/prototype: ${p}`));
  if (main.complete) {
    for (const name of screen.product_components ?? []) {
      if (!main.shown.has(name)) errors.push(`${at}/product_components: the screen lists ${name}, but its prototype does not show it: write an element with data-component="${name}"`);
    }
  }
  (screen.states ?? []).forEach((st, i) => {
    errors.push(...checkPrototype(st.prototype ?? '').problems.map((p) => `${at}/states/${i}/prototype: ${p}`));
  });
  errors.checkedPrototype = true;
}

const RULES = {
  'ygg.ui/v1': uiRules,
  'ygg.ui-outline/v1': outlineRules,
  'ygg.ui-recipes/v1': (d) => {
    const errors = [];
    if (!d.blocked) recipeRules(d.components ?? [], errors);
    return errors;
  },
  'ygg.ui-screen/v1': screenRules,
  'ygg.ui-review/v1': reviewRules,
  'ygg.check/v1': (d) => {
    const passed = new Set(d.passed_tests ?? []);
    const errors = [];
    (d.failures ?? []).forEach((f, i) => {
      if (f.test !== undefined && f.test !== '' && passed.has(f.test)) errors.push(`/failures/${i}/test: the test ${f.test} is listed as passed and as failed`);
    });
    return errors;
  },
  'ygg.design/v1': (d) => dupIds(d.open_questions, '/open_questions', 'the open question id'),
  'ygg.review/v1': (d) => dupIds(d.findings, '/findings', 'the finding id'),
  'ygg.implement/v1': (d) => dupIds(d.disputes, '/disputes', 'the finding id', ' in the disputes: a finding is disputed once'),
  'ygg.decisions/v1': (d) => {
    const errors = dupIds(d.decisions, '/decisions', 'the decision id');
    if (!(d.decisions?.length) && !(d.answers?.length) && !d.reason) errors.push('(document): the file holds no decision, no answer and no reason');
    return errors;
  },
};

async function verdict(doc) {
  const contract = process.env.YGG_OUTPUT_CONTRACT ?? '';
  validators ??= await load();
  const validate = validators(contract);
  let errors;
  let note = false; // a prototype was read: say what that check leaves to the join
  if (validate(doc)) {
    errors = (RULES[contract]?.(doc)) ?? [];
    note = errors.checkedPrototype === true;
  } else errors = (validate.errors ?? []).filter((e) => e.keyword !== 'if').map(sentence);
  if (errors.length === 0) return { text: `accepted: the document is a valid ${contract}${note ? ` (${PROTOTYPE_NOTE})` : ''}` };
  errors = sortedDistinct(errors);
  if (note) errors.push(`(document): ${PROTOTYPE_NOTE}`);
  return { error: true, text: `${contract}: the document breaks its contract.\n${errors.join('\n')}` };
}

function parseDocument(text) {
  let doc;
  try { doc = JSON.parse(text); } catch (e) { throw new Refusal(`(document) is not one JSON document: ${e.message}`); }
  if (doc === null || typeof doc !== 'object' || Array.isArray(doc)) throw new Refusal('(document) must be a JSON object');
  return doc;
}

// parseOutputString reads an output given as a string: it must hold exactly one JSON object, and the refusal says what it held.
function parseOutputString(s) {
  const shown = s.length > 80 ? `${s.slice(0, 80)}...` : s;
  let doc;
  try { doc = JSON.parse(s); } catch (e) { throw new Refusal(`output is a string that does not hold one JSON object: ${e.message} (it starts: ${shown})`); }
  if (doc === null || typeof doc !== 'object' || Array.isArray(doc)) {
    const kind = doc === null ? 'null' : Array.isArray(doc) ? 'an array' : typeof doc;
    throw new Refusal(`output is a string that does not hold one JSON object: it holds ${kind} (it starts: ${shown})`);
  }
  return doc;
}

// readDraft reads a draft under out/ in the session's working directory: no absolute path, no .. segment, no
// symlink on any segment, a regular file of at most 4 MiB.
function readDraft(file) {
  if (typeof file !== 'string' || file === '') throw new Refusal('file must be the path of a draft under out/');
  if (file.includes('\0') || path.isAbsolute(file)) throw new Refusal('file must be relative to the working directory');
  if (file.endsWith('/')) throw new Refusal('file must name a file');
  const segs = file.split('/').filter((s) => s !== '' && s !== '.');
  if (segs.includes('..')) throw new Refusal('file may not hold a .. segment');
  if (segs.length < 2 || segs[0] !== 'out') throw new Refusal('file must be a draft under out/');
  let p = process.cwd();
  for (const seg of segs) {
    p = path.join(p, seg);
    let st;
    try { st = fs.lstatSync(p); } catch { throw new Refusal(`${file} does not exist`); }
    if (st.isSymbolicLink()) throw new Refusal(`${file} goes through a symbolic link, which is refused`);
    if (seg === segs[segs.length - 1] && !st.isFile()) throw new Refusal(`${file} is not a regular file`);
  }
  let fd;
  try {
    // O_NONBLOCK: a FIFO swapped in after the lstat must not stop the server.
    fd = fs.openSync(p, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
    // The opened file must sit under the real out/: a directory swapped for a link after the lstat is caught here.
    const opened = fs.readlinkSync(`/proc/self/fd/${fd}`);
    if (!opened.startsWith(path.join(fs.realpathSync(process.cwd()), 'out') + path.sep)) throw new Refusal(`${file} is not under out/`);
    const st = fs.fstatSync(fd);
    if (!st.isFile()) throw new Refusal(`${file} is not a regular file`);
    if (st.size > MAX_FILE) throw new Refusal(`${file} is ${st.size} bytes, over the limit of ${MAX_FILE}`);
    const buf = Buffer.alloc(st.size);
    let n = 0;
    while (n < st.size) {
      const r = fs.readSync(fd, buf, n, st.size - n, n);
      if (r === 0) break;
      n += r;
    }
    return buf.subarray(0, n).toString('utf8');
  } catch (e) {
    if (e instanceof Refusal) throw e;
    throw new Refusal(`${file} can't be read: ${e.code ?? e.message}`);
  } finally {
    if (fd !== undefined) fs.closeSync(fd);
  }
}

async function callTool(name, args) {
  const keys = Object.keys(args);
  const only = (...allowed) => {
    const extra = keys.filter((k) => !allowed.includes(k));
    if (extra.length) throw new Refusal(`unknown argument ${extra.join(', ')}`);
  };
  let doc;
  if (name === 'check') {
    only('file');
    if (!('file' in args)) throw new Refusal('check needs file');
    doc = parseDocument(readDraft(args.file));
  } else {
    only('output', 'file');
    if (('output' in args) === ('file' in args)) throw new Refusal('submit takes output or file, one of them');
    if ('file' in args) doc = parseDocument(readDraft(args.file));
    else {
      doc = args.output;
      // A model may pass the object as a JSON string (the probe saw Claude Code do it): exactly one JSON object.
      if (typeof doc === 'string') doc = parseOutputString(doc);
      if (doc === null || typeof doc !== 'object' || Array.isArray(doc)) throw new Refusal('output must be a JSON object');
    }
  }
  return verdict(doc);
}

function reply(id, body) { process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id, ...body }) + '\n'); }
function fail(id, code, message) { reply(id, { error: { code, message } }); }

async function handle(line) {
  let req;
  try { req = JSON.parse(line); } catch { return fail(null, -32700, 'parse error'); }
  if (req === null || typeof req !== 'object' || Array.isArray(req) || typeof req.method !== 'string') return fail(req?.id ?? null, -32600, 'invalid request');
  const { id, method } = req;
  if (id === undefined) return; // a notification gets no answer
  switch (method) {
    case 'initialize':
      return reply(id, { result: { protocolVersion: PROTOCOL, capabilities: { tools: {} }, serverInfo: { name: 'ygg', version: '1.0.0' } } });
    case 'ping':
      return reply(id, { result: {} });
    case 'tools/list':
      return reply(id, { result: { tools: TOOLS } });
    case 'tools/call': {
      const p = req.params;
      const tool = p && TOOLS.find((t) => t.name === p.name);
      if (!tool) return fail(id, -32602, `unknown tool ${JSON.stringify(p?.name)}`);
      const args = p.arguments ?? {};
      if (typeof args !== 'object' || Array.isArray(args) || args === null) return fail(id, -32602, 'arguments must be an object');
      try {
        const r = await callTool(tool.name, args);
        return reply(id, { result: { content: [{ type: 'text', text: r.text }], ...(r.error ? { isError: true } : {}) } });
      } catch (e) {
        if (!(e instanceof Refusal)) throw e;
        return reply(id, { result: { content: [{ type: 'text', text: e.message }], isError: true } });
      }
    }
    default:
      return fail(id, -32601, `method not found: ${method}`);
  }
}

// broken answers a request that hit an internal fault, so that the client is never left waiting: a tool result
// that says the tool is broken, or a JSON-RPC internal error. A notification gets nothing.
function broken(line, e) {
  let req;
  try { req = JSON.parse(line); } catch { return; }
  if (req === null || typeof req !== 'object' || req.id === undefined) return;
  const message = `ygg-submit is broken: ${e?.message ?? e}`;
  if (req.method === 'tools/call') reply(req.id, { result: { content: [{ type: 'text', text: message }], isError: true } });
  else fail(req.id, -32603, message);
}

// One request at a time, in order; the server ends when its input does.
let queue = Promise.resolve();
readline.createInterface({ input: process.stdin, crlfDelay: Infinity }).on('line', (line) => {
  if (line.trim() === '') return;
  queue = queue.then(() => handle(line)).catch((e) => {
    process.stderr.write(`ygg-submit: ${e.stack ?? e}\n`);
    broken(line, e);
  });
});
