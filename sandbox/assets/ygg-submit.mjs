#!/opt/ygg/bin/node
// ygg-submit: the stdio MCP server through which a session hands back its typed output (change typed-boundaries,
// design section 3). The agent CLI starts it as a child process inside the work container, with the agent's own
// rights and no network. It offers two tools:
//   submit  {output: object (or a string holding one)} | {file: string} | {openapi_file: string} | {features_dir: string}
//           checks the output against $YGG_OUTPUT_CONTRACT: "accepted", or the errors
//   check   {file: string} | {openapi_file: string} | {features_dir: string}  checks a draft under out/ the same way
// openapi_file is for ygg.contract/v1: a file under out/ (out/openapi.yaml) whose bytes are the OpenAPI text, checked as
// {"openapi": <its text>}, so a model hands in its document as it wrote it and retypes none of it into a JSON string.
// features_dir is for ygg.scenarios/v1: a folder under out/ (out/scenarios) whose regular .feature files, in the order
// of their names, are the answer's files, checked as {"files": [{"name": <file name>, "text": <its text>}, ...]}.
// It writes nothing, ever: Odin takes the document from the session's tool call and validates it again, so this
// tool only helps the model repair in-session and is never trusted. The file form reads a regular file under the
// session's working directory's out/. For a UI design it also reads two files of the copy of the design input that
// Odin puts in a design session's workspace, where they are there: design/reference/components.css (the classes and
// the steps of data-gap) and design/tokens.json (the button variant). For the scenarios it also reads two files that
// the scenarios step's inputs put in its workspace, where they are there: inputs/scenario_steps.txt (the step patterns)
// and inputs/contract.yaml (the binding contract). It reads nothing else.
//
// Layout in the image: /opt/ygg/bin/ygg-submit (this file), /opt/ygg/lib/ygg-submit/node_modules (ajv, and yaml, which
// reads the text of an API contract), /opt/ygg/schemas
// (the contracts' schemas, and prototype-vocabulary.json: gungnir's lists and limits of a UI design, generated from its
// schema package).
import fs from 'node:fs';
import path from 'node:path';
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
  'ygg.graph-view/v1': 'graph-view.schema.json',
  'ygg.graph-store/v1': 'graph-store.schema.json',
  'ygg.run-view/v1': 'run-view.schema.json',
  'ygg.run-list/v1': 'run-list.schema.json',
  'ygg.workspace-list/v1': 'workspace-list.schema.json',
  'ygg.process/v1': 'process.schema.json',
  'ygg.contract/v1': 'contract.schema.json',
  'ygg.scenarios/v1': 'scenarios.schema.json',
  'ygg.proposal/v1': 'proposal.schema.json',
  'ygg.delta/v1': 'delta.schema.json',
  'ygg.experiment-retro/v1': 'experiment-retro.schema.json',
  'ygg.tracker-item/v1': 'tracker-item.schema.json',
  'ygg.tracker-stages/v1': 'tracker-stages.schema.json',
  'ygg.tracker-protocol/v1': 'tracker-protocol.schema.json',
};

const CONTRACT_API = 'ygg.contract/v1';
const CONTRACT_SCENARIOS = 'ygg.scenarios/v1';
const OPENAPI_FILE = `For ${CONTRACT_API} only: the OpenAPI document as a file under out/ (out/openapi.yaml, at most 4 MiB, UTF-8), ` +
  'checked as {"openapi": <its text>}. Use it rather than copying the document into a JSON string.';
const FEATURES_DIR = `For ${CONTRACT_SCENARIOS} only: the folder of your feature files under out/ (out/scenarios). Every .feature ` +
  'file in it, in the order of their names, is a file of the answer, named by its file name; the folder holds nothing else ' +
  '(at most 4 MiB in all, UTF-8). Use it rather than copying the files into a JSON string.';

// DRAFT_FORMS are the forms of a draft that one contract alone takes, beside file: by its argument, the contract, its
// description and a short one for the tools' own descriptions.
const DRAFT_FORMS = {
  openapi_file: { contract: CONTRACT_API, description: OPENAPI_FILE, short: 'the OpenAPI document as a file under out/' },
  features_dir: { contract: CONTRACT_SCENARIOS, description: FEATURES_DIR, short: 'the folder of your feature files under out/' },
};

// toolsFor returns the tools a session of the contract sees: a form of DRAFT_FORMS only to a session of its contract,
// so a model never tries a form its contract does not take.
function toolsFor(contract) {
  const [form, f] = Object.entries(DRAFT_FORMS).find(([, v]) => v.contract === contract) ?? [];
  const drafts = { file: { type: 'string', description: 'A draft under out/, relative to the working directory (at most 4 MiB).' } };
  if (form) drafts[form] = { type: 'string', description: f.description };
  return [
    {
      name: 'submit',
      description: (form
        ? `Hand back your output. Give exactly one of output (the object itself), file (a draft file under out/) or ${form} (${f.short}). `
        : 'Hand back your output. Give exactly one of output (the object itself) or file (a draft file under out/). ') +
        'It answers "accepted", or the errors to fix and submit again. It writes nothing.',
      inputSchema: { type: 'object', properties: { output: { type: 'object', description: 'The output document, inline.' }, ...drafts }, additionalProperties: false },
    },
    {
      name: 'check',
      description: (form
        ? `Check a draft of your output, under out/, without handing it back. Give exactly one of file or ${form}. `
        : 'Check a draft of your output, a file under out/, without handing it back. ') +
        'It answers "accepted" or the errors. It writes nothing.',
      inputSchema: { type: 'object', properties: drafts, additionalProperties: false },
    },
  ];
}

// A refusal the model can act on: it goes back as the tool's result with isError set.
class Refusal extends Error {}

let validators; // contract id -> validate function, built on first use
// gungnir's lists and limits of a UI design, read on first use: {elements: {name: [attributes]}, attributes, images,
// dark_images: {dark: light}, page_class, gap_classes, max_paragraph_words, max_prototype_words, densities, failure_kind,
// design_kinds, max_failure_states, max_design_states, entities: {name: code point}}
let vocabulary;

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

// briefRules is gungnir's checkBrief: a screen with a brief names what a person must see first, and a density. The schema
// of an outline holds both; a design (ygg.ui/v1) may have no brief at all, so the rule is said here of one that has a part.
function briefRules(at, s, errors) {
  if ((s.first_read ?? '') === '' && (s.primary_action ?? '') === '' && (s.density ?? '') === '') return;
  if ((s.first_read ?? '') === '') errors.push(`${at}/first_read: the screen ${s.id} has no first_read: say in one sentence what a person must see first`);
  if ((s.density ?? '') === '') errors.push(`${at}/density: the screen ${s.id} has no density: use one of ${vocab().densities.join(', ')}`);
}

// stateRules is the part of gungnir's checkStates the schema does not hold: a state id used twice, and more states of a
// kind than a screen holds, the failures and the others counted apart. A state with no kind is a failure, as in a design
// written before the kinds. The schema holds the kinds and a failure's requirement.
function stateRules(at, s, errors) {
  const v = vocab();
  const seen = new Set();
  let failures = 0;
  let others = 0;
  (s.states ?? []).forEach((st, j) => {
    if (seen.has(st.id)) errors.push(`${at}/states/${j}/id: the state ${st.id} of the screen ${s.id} is used twice`);
    seen.add(st.id);
    if ((st.kind ?? v.failure_kind) === v.failure_kind) failures++;
    else others++;
  });
  if (failures > v.max_failure_states) errors.push(`${at}/states: the screen ${s.id} holds ${failures} failure states, at most ${v.max_failure_states}`);
  if (others > v.max_design_states) {
    const kinds = v.design_kinds;
    errors.push(`${at}/states: the screen ${s.id} holds ${others} states of the kinds ${kinds.slice(0, -1).join(', ')} and ${kinds[kinds.length - 1]}, at most ${v.max_design_states}`);
  }
}

// shellRules is the part of gungnir's checkShells the schema does not hold: a shell named twice, and a header or a footer
// that the check of a prototype's markup refuses, read as gungnir's CheckShell reads it, with what the design input
// gives. A link of a shell goes to one of screens, the screen ids of the same document. It returns the names of the shells.
function shellRules(shells, screens, errors, ctx) {
  const names = new Set();
  const { steps, primary, classes } = ctx.design();
  shells.forEach((sh, i) => {
    if (names.has(sh.name)) errors.push(`/shells/${i}/name: the shell ${sh.name} is listed twice`);
    names.add(sh.name);
    for (const part of ['header', 'footer']) {
      const read = new PrototypeCheck({ shell: true, screens, steps, primary, classes }).result(sh[part] ?? '');
      errors.push(...read.problems.map((p) => `/shells/${i}/${part}: ${p}`));
    }
    ctx.markup = true;
  });
  return names;
}

// outlineRules is gungnir's UIOutline.Check: a screen id or address used twice, an address of a path the factory keeps,
// a flow to a screen the outline lacks (#existing-<id> names one the project has), a component listed twice or made again
// from a base one, a component a screen uses that the outline does not list, a shell named twice or with markup a
// prototype may not hold, a screen that names a shell the outline does not list, a state id used twice, and more states
// of a kind than a screen holds.
function outlineRules(d, ctx) {
  if (d.blocked) return [];
  const errors = [];
  const components = new Set();
  (d.components ?? []).forEach((c, i) => {
    if (BASE_COMPONENTS.includes(c.name)) errors.push(`/components/${i}/name: ${c.name} is a base component; a product component takes another name`);
    if (components.has(c.name)) errors.push(`/components/${i}/name: the component ${c.name} is listed twice`);
    components.add(c.name);
  });
  const shells = shellRules(d.shells ?? [], (d.screens ?? []).map((s) => s.id), errors, ctx);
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
    if (s.shell !== '' && !shells.has(s.shell)) errors.push(`${at}/shell: screen ${s.id} names the shell ${s.shell}, which the outline's shells do not list`);
    for (const name of s.components) {
      if (!components.has(name)) errors.push(`${at}/components: screen ${s.id} uses ${name}, which the outline's components do not list`);
    }
    stateRules(at, s, errors);
  });
  (d.flows ?? []).forEach((f, i) => {
    for (const id of [f.from, f.to]) {
      if (!screens.has(id) && !id.startsWith('#existing-')) errors.push(`/flows/${i}: the flow names ${id}, which is no screen of the outline`);
    }
  });
  return errors;
}

// screenRules is gungnir's UIScreen.Check: a state id used twice. Whether the ids are the outline's is Odin's. It also
// reads each prototype. A screen's answer holds no recipe and no other screen, and a screen session's workspace holds
// neither the recipes nor the outline, so the prototypes are read without them (JOIN_NOTE).
function screenRules(d, ctx) {
  if (d.blocked) return [];
  const errors = [];
  const seen = new Set();
  (d.states ?? []).forEach((st, i) => {
    if (seen.has(st.id)) errors.push(`/states/${i}/id: the state ${st.id} is used twice`);
    seen.add(st.id);
  });
  prototypeErrors(d, '', errors, ctx, { screens: null, parts: null });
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

// uiRules is gungnir's UI.Check: the rules of the recipes, a screen id or address used twice, an address of a path the
// factory keeps, a flow or a screen that names what the design lacks, and the outline's rules of the brief, the shells and
// the states. It also reads each prototype, which gungnir leaves to Odin, with what Odin gives gungnir's check of the
// same document (odin's uipage): the ids of its screens, and the parts of each of its recipes by the component's name.
function uiRules(d, ctx) {
  if (d.blocked) return [];
  const errors = [];
  const components = recipeRules(d.components ?? [], errors);
  const ids = (d.screens ?? []).map((s) => s.id);
  const parts = new Map();
  for (const c of d.components ?? []) parts.set(c.name, c.parts.map((p) => p.part));
  const shells = shellRules(d.shells ?? [], ids, errors, ctx);
  const screens = new Set();
  const addresses = new Set();
  (d.screens ?? []).forEach((s, i) => {
    const at = `/screens/${i}`;
    const why = addressRefusal(s.address);
    if (why) errors.push(`${at}/address: ${why}`);
    else if (addresses.has(s.address)) errors.push(`${at}/address: the address ${s.address} is used twice`);
    addresses.add(s.address);
    briefRules(at, s, errors);
    if ((s.shell ?? '') !== '' && !shells.has(s.shell)) errors.push(`${at}/shell: screen ${s.id} names the shell ${s.shell}, which the design's shells do not list`);
    stateRules(at, s, errors);
    if (screens.has(s.id)) errors.push(`${at}/id: the screen id ${s.id} is used twice`);
    screens.add(s.id);
    for (const name of s.product_components) {
      if (!components.has(name)) errors.push(`${at}/product_components: screen ${s.id} uses ${name}, which no recipe describes`);
    }
    prototypeErrors(s, at, errors, ctx, { screens: ids, parts });
  });
  (d.flows ?? []).forEach((f, i) => {
    for (const id of [f.from, f.to]) if (!screens.has(id)) errors.push(`/flows/${i}: the flow names ${id}, which is no screen`);
  });
  return errors;
}


// The prototype rules (gungnir CheckPrototype and CheckShell, spec §4.2). The elements, attributes, pictures, layout
// classes, word budgets and entities come from prototype-vocabulary.json, which is generated from gungnir; what the markup
// must be, as XHTML, is read below the way gungnir's reader (Go's encoding/xml, strict, with the HTML entities) reads it.
// The names below are gungnir's own, which it does not export: a parity test holds each to gungnir's check.
//
// What gungnir's check takes from its context this one reads where the session has it: the classes, the steps of data-gap
// and the button variant from the design input's copy in the workspace (designInput), and the screens and the recipes
// from a design that holds them (ygg.ui/v1). A screen's answer (ygg.ui-screen/v1) holds neither, and its workspace
// neither: its prototypes are read without them, and Odin's join, which runs the whole check, may still refuse one.
const VOID_ELEMENTS = ['br', 'hr', 'img', 'input'];
const SVG_NS = 'http://www.w3.org/2000/svg';
const XML_NS = 'http://www.w3.org/XML/1998/namespace';
const PREFIXED = /^(data|aria)-[a-z0-9-]+$/;
const FRAGMENT = /^[A-Za-z0-9_-]*$/;
const SCREEN_ID = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/;
const HEADING = /^h[1-6]$/;
const NAV_CLASS = 'ds-nav';            // the navigation, which belongs to a shell
const NAV_COMPONENT = 'navigation';    // the same, as a base component
const BUTTON_CLASS = 'ds-btn';         // a link with it is drawn as a button
const SECONDARY_BUTTON = 'outlined';   // the secondary button, whatever the primary variant
const ROW_CLASSES = ['ds-row', 'ds-stack', NAV_CLASS]; // the classes that set the space between the children of an element
const NARROW = 'narrow';               // the one value of data-width
const NAME_WORDS = 6;                  // the first words that name an element in a reason
const NAME_LENGTH = 48;                // and the most characters of them
const STYLESHEET = ['design', 'reference', 'components.css']; // where a design session's workspace holds the reference stylesheet
const TOKENS = ['design', 'tokens.json'];                     // and the design system
const CSS_CLASS = /\.([A-Za-z_][A-Za-z0-9_-]*)/g; // odin's cssClass: every name after a dot
const NOTE = 'this check reads the markup with what the workspace holds';
const JOIN_NOTE = 'it has no recipe and no outline for a screen\'s answer, so it did not read whether a product component has a recipe, ' +
  'whether a data-part is a part of its recipe, nor whether a link goes to a screen: the join may still refuse a prototype that passed it';

// Go's white space (unicode.IsSpace), where strings.Fields parts a text and strings.TrimSpace trims it. \s of a JS
// pattern is another set: it takes U+FEFF and leaves U+0085.
const GO_SPACE = '\\t\\n\\v\\f\\r \\u0085\\u00A0\\u1680\\u2000-\\u200A\\u2028\\u2029\\u202F\\u205F\\u3000';
const GO_SPACES = new RegExp(`[${GO_SPACE}]+`, 'u');
const GO_TRIM = new RegExp(`^[${GO_SPACE}]+|[${GO_SPACE}]+$`, 'gu');
// GO_EDGE_SPACE looks at a string's two ends only: GO_TRIM's second branch is tried at each space of a long run inside
// the string, which is quadratic.
const GO_EDGE_SPACE = new RegExp(`^[${GO_SPACE}]|[${GO_SPACE}]$`, 'u');
const HALF_PAIR = /[\uD800-\uDFFF]/gu; // half a surrogate pair, which a JSON string may hold and a Go string may not
const GO_PRINT = /^[\p{L}\p{M}\p{N}\p{P}\p{S} ]$/u; // what Go prints as it is: a letter, a mark, a number, punctuation, a symbol, a space

// fields is Go's strings.Fields: the words of s, parted at white space.
function fields(s) { return s.split(GO_SPACES).filter((w) => w !== ''); }

// blank is Go's strings.TrimSpace(s) == "".
function blank(s) { return fields(s).length === 0; }

// goQuote is Go's %q of a string (strconv.Quote), which gungnir's reasons quote a value with.
function goQuote(s) {
  const escapes = { '\x07': 'a', '\b': 'b', '\f': 'f', '\n': 'n', '\r': 'r', '\t': 't', '\v': 'v' };
  let out = '"';
  for (const ch of s) {
    const c = ch.codePointAt(0);
    if (ch === '"' || ch === '\\') out += `\\${ch}`;
    else if (GO_PRINT.test(ch)) out += ch;
    else if (Object.hasOwn(escapes, ch)) out += `\\${escapes[ch]}`;
    else if (c < 0x20 || c === 0x7F) out += `\\x${c.toString(16).padStart(2, '0')}`;
    else if (c < 0x10000) out += `\\u${c.toString(16).padStart(4, '0')}`;
    else out += `\\U${c.toString(16).padStart(8, '0')}`;
  }
  return `${out}"`;
}

class XMLSyntaxError extends Error {}

const NAME_START = /[A-Za-z_:\u0080-\u{10FFFF}]/u;
const NAME_CHAR = /[A-Za-z0-9_:.\-\u0080-\u{10FFFF}]/u;
const XML_CHAR = /^[\t\n\r -퟿-�\u{10000}-\u{10FFFF}]*$/u;
const ENTITY = /^&(?:#x([0-9a-fA-F]+)|#([0-9]+)|([A-Za-z_:][A-Za-z0-9_:.\-]*));/;
const XML_SPACE = /[ \t\r\n]/;

const XML_ENTITIES = { lt: '<', gt: '>', amp: '&', apos: "'", quot: '"' };

// decodeText reads the entities of a run of text or of an attribute value, as Go's strict reader does, and refuses a
// character XML does not have, a lone &, an entity it does not know, and ]]>. entities gives the code point of each
// named entity of HTML. A line ending of any kind is read as a line feed.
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
      if (Object.hasOwn(XML_ENTITIES, name)) out += XML_ENTITIES[name];
      else if (Object.hasOwn(entities, name)) out += String.fromCodePoint(entities[name]);
      else throw new XMLSyntaxError(`invalid character entity &${name};`);
    } else {
      const n = hex !== undefined ? parseInt(hex, 16) : parseInt(dec, 10);
      const ok = n === 9 || n === 10 || n === 13 || (n >= 0x20 && n <= 0xD7FF) || (n >= 0xE000 && n <= 0xFFFD) || (n >= 0x10000 && n <= 0x10FFFF);
      if (!ok) throw new XMLSyntaxError(`invalid character entity ${all}`);
      out += String.fromCodePoint(n);
    }
    i += all.length - 1;
  }
  return out.replace(/\r\n?/g, '\n');
}

// cdataText reads the text of a CDATA section: no entity, the same characters and line endings.
function cdataText(raw) {
  if (!XML_CHAR.test(raw)) throw new XMLSyntaxError('invalid character in the markup');
  return raw.replace(/\r\n?/g, '\n');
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
    if (src.startsWith('![CDATA[', i)) { i += 8; yield { kind: 'text', text: cdataText(until(']]>', 'a CDATA section')) }; continue; }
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

// linkTo is gungnir's link rule: a link goes to a place on the page (#id), or to the page of a screen (<id>.html) or a
// place on it. screens are the ids a link may go to; with null the check does not know them, and takes any file with the
// shape of a screen id.
function linkTo(href, screens) {
  const hash = href.indexOf('#');
  const file = hash < 0 ? href : href.slice(0, hash);
  if (hash >= 0 && !FRAGMENT.test(href.slice(hash + 1))) return false;
  if (file === '') return hash >= 0;
  if (!file.endsWith('.html')) return false;
  const id = file.slice(0, -5);
  return screens === null ? SCREEN_ID.test(id) : screens.includes(id);
}

// newElement is what the static rules keep of an open element (gungnir's element).
function newElement(name, attrs) {
  const attribute = (key) => attrs.find((a) => a.space === '' && a.local === key)?.value ?? '';
  return {
    name,
    attribute,
    classes: fields(attribute('class')),
    kind: '',        // 'link', 'button' or '': a button is a button element or a link with the class ds-btn
    primary: false,  // a button of the company's variant
    collects: false, // it keeps its words: a paragraph, a heading, a link or a button, with all it holds
    said: '',
    label: attribute('aria-label'),
    alt: '',         // the alt of the first picture in a link or a button
    text: false,     // it holds text of its own, so a link in it is in a sentence
    last: null,      // its last child, when that is a link or a button and no other element followed
    named: false,    // the run of links and buttons that last ends has its reason
    beside: [],      // a link and a button that follow each other, each as its name in a reason
    heading: '',     // as a section, or as the markup outside any: the first words of its first heading
    buttons: [],     // and its primary buttons, each as its first words
  };
}

// firstWords returns the first words of text, as a reason names an element.
function firstWords(text) {
  const first = fields(text).slice(0, NAME_WORDS).join(' ');
  const runes = [...first];
  return runes.length > NAME_LENGTH ? runes.slice(0, NAME_LENGTH).join('').replace(GO_TRIM, '') : first;
}

// wordsOf returns the first words of e: of its text, or else of its aria-label, or else of the alt of a picture in it.
function wordsOf(e) {
  for (const text of [e.said, e.label, e.alt]) {
    const first = firstWords(text);
    if (first !== '') return first;
  }
  return '';
}

// called names a link or a button in a reason, by its first words.
function called(e) {
  const words = wordsOf(e);
  return words !== '' ? `the ${e.kind} ${goQuote(words)}` : `a ${e.kind} with no words`;
}

// PrototypeCheck reads one piece of markup as gungnir's prototypeChecker does, method for method, with gungnir's reasons:
// the prototype of a screen or of a state (CheckPrototype), or the header or the footer of a shell (CheckShell). It
// holds the lists, the one main in one page frame, the navigation, data-gap and data-width, the pictures, and the static
// rules: the word budgets, one primary button in a section, and a link beside a button.
//
// The options are gungnir's PrototypeContext. What only the design input holds: classes, the classes of the reference
// stylesheet, steps, the steps data-gap takes, and primary, the button variant the company chose. With no step the value
// of data-gap is not read, and with no variant the buttons are not counted, as in gungnir. What the design holds: screens,
// the ids a link goes to, parts, the parts of each recipe by its component's name, and products, the product components
// the screen of the page lists. A shell refuses every product component and part, as gungnir's does.
//
// gungnir is always given the classes, the screens and the recipes. This check may lack them: null for classes, screens
// or parts says it does not know them, and it then says only what gungnir says whatever they are. With no classes a
// class is not read. With no screens a link goes to any file with the shape of a screen id. With no recipes a
// data-part is refused only outside every product component, where no recipe can hold it, and a product component only
// when the screen does not list it: gungnir refuses that one too, as one the screen does not list or, when it has no
// recipe, as no recipe of the design.
class PrototypeCheck {
  constructor({ shell = false, screens = null, steps = [], primary = '', classes = null, parts = null, products = [] } = {}) {
    this.v = vocab();
    this.shell = shell;
    this.screens = screens;
    this.steps = steps;
    this.primary = primary;
    this.classes = classes;
    this.parts = parts;
    this.products = products;
    this.problems = [];
    this.statics = [];   // the reasons of the static rules, which are said only of markup that is well formed
    this.shown = new Set(); // the product components the markup carries, whether the check takes them or not
    this.complete = true;
    // What the walk saw of the one main and its page frame. Depth 1 is the root of the markup.
    this.root = [];      // the elements at the root, each as <name>
    this.rootText = false;
    this.inRoot = 0;     // the elements that an element at the root holds
    this.inText = false; // text that an element at the root holds
    this.pages = [];     // the elements with the class of the page frame: {name, depth}
    // What the walk keeps for the static rules.
    this.els = [];       // the open elements, the wrapping body first
    this.words = 0;      // the words in main
  }

  add(problem) { this.problems.push(problem); }

  // result reads body and returns the problems, the product components it shows, and whether the markup was read whole.
  // After a markup error the walk stops, as gungnir's does: shown is then incomplete, and no static rule is said.
  result(body) {
    try {
      this.body(body.replace(HALF_PAIR, '\uFFFD')); // as Go's JSON reader hands the text to gungnir
      if (!this.shell) {
        this.frame();
        this.budget();
      }
      this.problems.push(...this.statics);
    } catch (e) {
      if (!(e instanceof XMLSyntaxError)) throw e;
      this.complete = false;
      this.add(`the markup is not well-formed XHTML (${e.message}): close every element, as <br/> and <img ... />, and quote every attribute`);
    }
    return { problems: this.problems, shown: this.shown, complete: this.complete };
  }

  body(src) {
    const { v } = this;
    const open = [];   // the local names of the open elements, the wrapping body first
    const within = []; // for each, the data-component it is, or ''
    let closed = false;
    for (const t of xmlTokens(`<body>${src}</body>`, v.entities)) {
      switch (t.kind) {
        case 'start': {
          if (closed) throw new XMLSyntaxError('it closes the body the page puts it in');
          if (open.length === 0) { open.push('body'); within.push(''); this.opened('body', []); break; }
          let name = t.local;
          const svg = name === 'svg' || name === 'path';
          const known = Object.hasOwn(v.elements, name);
          const allowed = known ? v.elements[name] : [];
          if (!known || (t.space !== '' && !(svg && t.space === SVG_NS))) {
            if (t.space !== '') name = `${t.space}:${name}`;
            this.add(`<${name}> is not an element a prototype may use`);
          }
          const parent = open[open.length - 1];
          if (VOID_ELEMENTS.includes(parent)) this.add(`<${parent}> holds nothing`);
          if (name === 'main') {
            if (this.shell) this.add('<main> is not an element of a shell: Odin writes the header before the <main> of a screen and the footer after it');
            else if (open.slice(1).includes('main')) this.add('<main> is inside <main>: a prototype is one <main> element');
          }
          if (open.length === 1) this.root.push(`<${name}>`);
          else if (open.length === 2) this.inRoot++;
          const component = this.attributes(name, allowed, t.attrs, within, open.length);
          open.push(t.local);
          within.push(component);
          this.opened(name, t.attrs);
          break;
        }
        case 'end':
          open.pop();
          within.pop();
          this.closed();
          if (open.length === 0) closed = true;
          break;
        case 'text':
          if (closed && !blank(t.text)) throw new XMLSyntaxError('it closes the body the page puts it in');
          this.text(t.text);
          if (!blank(t.text)) {
            if (open.length === 1) this.rootText = true;
            else if (open.length === 2) this.inText = true;
          }
          if (open.length > 0 && VOID_ELEMENTS.includes(open[open.length - 1]) && t.text.length > 0) this.add(`<${open[open.length - 1]}> holds nothing`);
          break;
        case 'pi': this.add(`a prototype holds no processing instruction (<?${t.target})`); break;
        case 'directive': this.add('a prototype holds no declaration (<!...>)'); break;
        default: break; // a comment shows nothing
      }
    }
  }

  // attributes checks the attributes of element name and returns the data-component it is, or ''. within holds the
  // components of the elements around it, and depth says how deep the element is: 1 at the root of the markup.
  attributes(name, allowed, attrs, within, depth) {
    const { v } = this;
    let component = '';
    let part = '';
    let classes = [];
    let gap = null;   // data-gap and data-width, which the element's classes decide; null when it does not give them
    let width = null;
    const seen = new Set();
    for (const a of attrs) {
      if (a.local === 'xmlns' && a.space === '' && name === 'svg' && a.value === SVG_NS) continue; // HTML knows an inline svg without it
      const key = a.space !== '' ? `${a.space}:${a.local}` : a.local;
      if (seen.has(key)) { this.add(`<${name}> gives the attribute ${key} twice`); continue; }
      seen.add(key);
      if (!allowed.includes(key) && !v.attributes.includes(key) && !PREFIXED.test(key)) { this.add(`<${name}> may not have the attribute ${key}`); continue; }
      switch (key) {
        case 'class':
          classes = fields(a.value);
          if (this.classes === null) break;
          for (const c of classes) {
            if (!this.classes.has(c)) this.add(`the class ${c} is not one of the reference's components.css; style a part of your own with a recipe`);
          }
          break;
        case 'href':
          if (!linkTo(a.value, this.screens)) this.add(`href ${goQuote(a.value)}: a link goes to a place on the page (#id) or to the page of a screen (<id>.html)`);
          break;
        case 'src':
          if (Object.hasOwn(v.dark_images, a.value)) this.add(`src ${goQuote(a.value)}: name the file of light mode, ${v.dark_images[a.value]}: Odin shows the file of the mode on the page`);
          else if (!v.images.includes(a.value)) this.add(`src ${goQuote(a.value)}: a picture is one of ${v.images.join(', ')}`);
          break;
        case 'data-component': component = a.value; break;
        case 'data-part': part = a.value; break;
        case 'data-gap': gap = a.value; break;
        case 'data-width': width = a.value; break;
        default: break;
      }
    }
    this.layout(name, classes, gap, width, depth);
    if (!this.shell && (classes.includes(NAV_CLASS) || component === NAV_COMPONENT)) {
      const how = classes.includes(NAV_CLASS) ? `the class ${NAV_CLASS}` : `data-component="${NAV_COMPONENT}"`;
      this.add(`<${name}> is the navigation (${how}): the navigation belongs to a shell, which Odin writes around <main>, so a screen's prototype does not hold it`);
    }
    const product = component !== '' && !BASE_COMPONENTS.includes(component);
    if (this.shell) {
      // A shell is written before any recipe is, so it shows base components only: gungnir's rules, whole.
      if (part !== '') this.add(`data-part ${part} is no part of the recipe of a component around it`);
      if (product) this.add(`data-component ${component} is not a base component: a shell is around every screen that names it, so it shows base components only`);
      return component;
    }
    // A part is a part of the recipe of a component around the element. With no recipes, any product component around it
    // may hold the part.
    const holds = this.parts === null ? (n) => n !== '' && !BASE_COMPONENTS.includes(n) : (n) => this.parts.get(n)?.includes(part) ?? false;
    if (part !== '' && !within.some(holds)) this.add(`data-part ${part} is no part of the recipe of a component around it`);
    if (product) {
      this.shown.add(component);
      if (this.parts !== null && !this.parts.has(component)) this.add(`data-component ${component} is neither a base component nor a recipe of the design`);
      else if (!this.products.includes(component)) this.add(`the page shows ${component}, which the screen does not list in product_components`);
    }
    return component;
  }

  // layout checks what the layout classes of element name decide: data-gap, the gap of a stack, a row or a grid, and
  // data-width, the width of the page frame. It notes an element that is a page frame; a shell is in none, so its
  // data-width is not read.
  layout(name, classes, gap, width, depth) {
    const { v } = this;
    if (gap !== null) {
      const takes = v.gap_classes;
      if (!classes.some((c) => takes.includes(c))) {
        this.add(`<${name}> may not have data-gap: only an element with the class ${takes.slice(0, -1).join(', ')} or ${takes[takes.length - 1]} takes it`);
      } else if (this.steps.length > 0 && !this.steps.includes(gap)) {
        this.add(`data-gap ${goQuote(gap)} is not a step of the spacing scale: use one of ${this.steps.join(', ')}`);
      }
    }
    if (this.shell) return;
    const framed = classes.includes(v.page_class);
    if (framed) this.pages.push({ name, depth });
    if (width !== null) {
      if (!framed) this.add(`<${name}> may not have data-width: only the page frame, the element with the class ${v.page_class}, takes it`);
      else if (width !== NARROW) this.add(`data-width ${goQuote(width)}: the page frame takes data-width="${NARROW}", for a page of fields, or no data-width`);
    }
  }

  // frame checks what the walk saw of a prototype: it is one main element, and the content of main sits in one page
  // frame. Where the frame is can be said only of a prototype that is one main.
  frame() {
    const page = this.v.page_class;
    const oneMain = this.root.length === 1 && this.root[0] === '<main>' && !this.rootText;
    if (!oneMain) {
      let holds = this.root.join(', ');
      if (holds === '') holds = this.rootText ? 'text' : 'nothing';
      else if (this.rootText) holds += ' and text';
      this.add(`a prototype is one <main> element, and this one holds ${holds} at its root: Odin writes the shell, the header before <main> and the footer after it, so a prototype holds only <main>`);
    }
    const rule = `the content of <main> sits in one page frame, the class ${page} on <main> itself or on the only element in <main>, and nothing is outside it`;
    if (this.pages.length === 0) this.add(`no element has the class ${page}: ${rule}`);
    else if (this.pages.length > 1) this.add(`${this.pages.length} elements have the class ${page}: ${rule}`);
    else if (!oneMain || this.pages[0].depth === 1) return;
    else if (this.pages[0].depth > 2) this.add(`the class ${page} is on a <${this.pages[0].name}> that is not a child of <main>: ${rule}`);
    else if (this.inRoot > 1 || this.inText) this.add(`<main> holds something beside the element with the class ${page}: ${rule}`);
  }

  // The static rules (gungnir's ui_prototype_static.go). The walk tells them of each element that opens, of each text
  // and of each element that closes; a reason is given when the element it is about closes.

  // opened tells the static rules that element name opened. The body the walk wraps the markup in is the first.
  opened(name, attrs) {
    const e = newElement(name, attrs);
    if (name === 'button' || (name === 'a' && e.classes.includes(BUTTON_CLASS))) {
      e.kind = 'button';
      // A company whose button is outlined has one variant for its primary and its secondary button, so its buttons
      // are not counted.
      e.primary = this.primary !== '' && this.primary !== SECONDARY_BUTTON && e.attribute('data-variant') === this.primary;
    } else if (name === 'a') e.kind = 'link';
    e.collects = e.kind !== '' || name === 'p' || HEADING.test(name);
    if (name === 'br') this.say(' '); // a line break parts two words
    if (name === 'img') {
      for (const around of this.els) {
        if (around.kind !== '' && around.alt === '') around.alt = e.attribute('alt');
      }
    }
    this.els.push(e);
  }

  // say gives text to the open elements that collect their words. A paragraph inside a paragraph keeps its own.
  say(text) {
    let inner = false;
    for (let i = this.els.length - 1; i >= 0; i--) {
      const e = this.els[i];
      if (e.collects && !(e.name === 'p' && inner)) e.said += text;
      inner ||= e.name === 'p';
    }
  }

  // text tells the static rules of text in the innermost open element. The text of an option is no text of the
  // prototype. Each text is counted alone, so a word that an element parts counts as its pieces in the prototype, and
  // as one word in its paragraph.
  text(text) {
    if (this.els.length === 0 || this.els.some((e) => e.name === 'option')) return;
    this.say(text);
    const n = fields(text).length;
    if (n === 0) return;
    this.els[this.els.length - 1].text = true;
    if (this.els.some((e) => e.name === 'main')) this.words += n;
  }

  // group returns the open section nearest to the innermost element, or the body: the markup outside any section.
  group() {
    return this.els.findLast((e) => e.name === 'section') ?? this.els[0];
  }

  // closed tells the static rules that the innermost open element closed, and gives the reasons that are about it.
  closed() {
    const { v } = this;
    const e = this.els.pop();
    const root = this.els.length === 0;
    const n = fields(e.said).length;
    if (e.name === 'p' && n > v.max_paragraph_words) {
      this.statics.push(`the paragraph that starts ${goQuote(wordsOf(e))} has ${n} words, and a paragraph holds at most ${v.max_paragraph_words}: say it in fewer words`);
    }
    if (!e.text && !e.classes.some((c) => ROW_CLASSES.includes(c))) {
      const where = root ? 'at the root of the markup, in neither a row nor a stack' : `in a <${e.name}> that is neither a row nor a stack`;
      for (const [first, second] of e.beside) {
        this.statics.push(`${first} and ${second} follow each other ${where}: put them in an element with the class ds-row or ds-stack, which sets the space between them`);
      }
    }
    if ((e.name === 'section' || root) && e.buttons.length > 1) {
      let where = 'the markup outside any section';
      if (!root) where = e.heading === '' ? 'a section with no heading' : `the section ${goQuote(e.heading)}`;
      this.statics.push(`${where} holds ${e.buttons.length} ${this.primary} buttons (${e.buttons.join(', ')}), and it holds at most one, the button of its main action: ` +
        `the secondary button is ${SECONDARY_BUTTON}, so give the others data-variant="${SECONDARY_BUTTON}"`);
    }
    if (root) return;

    const words = wordsOf(e);
    if (HEADING.test(e.name) && this.group().heading === '') this.group().heading = words;
    if (e.primary) this.group().buttons.push(words !== '' ? goQuote(words) : 'one with no words');

    const parent = this.els[this.els.length - 1];
    if (e.kind === '') {
      parent.last = null;
      parent.named = false;
      return;
    }
    if (parent.last !== null && parent.last.kind !== e.kind && !parent.named) {
      parent.beside.push([called(parent.last), called(e)]);
      parent.named = true; // one reason for a run of links and buttons, about its first two
    }
    parent.last = e;
  }

  // budget checks the words of a whole prototype, when its walk is over.
  budget() {
    const most = this.v.max_prototype_words;
    if (this.words > most) {
      this.statics.push(`the prototype has ${this.words} words, and a prototype holds at most ${most}, with its headings, its labels and its buttons counted: show less, and say it in fewer words`);
    }
  }
}

// prototypeErrors checks the prototype of a screen and of each of its states, and that each listed product component
// is shown in the screen's own prototype (a state's prototype need not show any). at is the screen's pointer. screens
// and parts are the design's screens and recipes, or null where the document does not hold them.
function prototypeErrors(screen, at, errors, ctx, { screens, parts }) {
  const options = { ...ctx.design(), screens, parts, products: screen.product_components ?? [] };
  const main = new PrototypeCheck(options).result(screen.prototype ?? '');
  errors.push(...main.problems.map((p) => `${at}/prototype: ${p}`));
  if (main.complete) {
    for (const name of screen.product_components ?? []) {
      if (!main.shown.has(name)) errors.push(`${at}/product_components: the screen lists ${name}, but its prototype does not show it: write an element with data-component="${name}"`);
    }
  }
  (screen.states ?? []).forEach((st, i) => {
    errors.push(...new PrototypeCheck(options).result(st.prototype ?? '').problems.map((p) => `${at}/states/${i}/prototype: ${p}`));
  });
  ctx.markup = true;
  if (parts === null) ctx.unjoined = true;
}

// designInput reads what the prototype rules take from the design input, where the session's workspace holds Odin's
// copy of it (design/, beside out/). From the reference stylesheet: the classes, as Odin's design.Classes reads them
// (the comments taken out, then every name after a dot), and the steps of data-gap, as gungnir's GapSteps reads them
// (the number of each [data-gap="N"] selector, once, in the stylesheet's order, the comments left in). From tokens.json:
// the button variant the company chose (components.button). A stylesheet that is not there gives no class list (null)
// and no step, and a tokens.json that is not there, or that does not hold the value, gives no variant: the rule that
// needs each is then not said.
function designInput() {
  const css = readDesign(STYLESHEET);
  const classes = css === null ? null : new Set([...withoutComments(css).matchAll(CSS_CLASS)].map((m) => m[1]));
  const steps = [];
  for (const m of (css ?? '').matchAll(/\[data-gap="([0-9]+)"\]/g)) {
    if (!steps.includes(m[1])) steps.push(m[1]);
  }
  let primary = '';
  try {
    const button = JSON.parse(readDesign(TOKENS) ?? 'null')?.components?.button;
    if (typeof button === 'string') primary = button;
  } catch { /* a tokens.json that is not JSON names no variant */ }
  return { classes, steps, primary };
}

// withoutComments is css with what odin's cssComment matches taken out, the pattern (?s)/\*.*?\*/ of Go: each /* with all
// up to the first */ after it. A /* that nothing closes stays, with all after it. It is a walk and not that pattern,
// because a JS pattern reads a stylesheet of comments that nothing closes in a time that grows with the square of its
// length, and Go's does not: a test holds the two to the same classes.
function withoutComments(css) {
  let out = '';
  let from = 0;
  for (;;) {
    const open = css.indexOf('/*', from);
    const close = open < 0 ? -1 : css.indexOf('*/', open + 2);
    if (close < 0) return out + css.slice(from);
    out += css.slice(from, open);
    from = close + 2;
  }
}

// markupNote says which rules the check of a prototype's and a shell's markup did not read, for lack of what they
// need, or '' when it read no markup or left no rule out.
function markupNote(ctx) {
  if (!ctx.markup) return '';
  const notes = [];
  if (ctx.unjoined) notes.push(JOIN_NOTE);
  const { classes, steps, primary } = ctx.design();
  if (classes === null) notes.push(`it found no ${STYLESHEET.join('/')}, so it did not read the classes`);
  if (steps.length === 0) notes.push(`it found no step of data-gap in ${STYLESHEET.join('/')}, so it did not read the value of a data-gap`);
  if (primary === '') notes.push(`it found no button variant in ${TOKENS.join('/')}, so it did not count the primary buttons`);
  return notes.length === 0 ? '' : `${NOTE}: ${notes.join('; ')}`;
}

// ---- ygg.contract/v1: gungnir's APIContract.Operations (schema/api_contract.go), the rules its schema cannot say ----
// The text is read with yaml (eemeli/yaml, pinned in submit/package-lock.json) into a tree shaped as go-yaml's Node
// (goNode), and every rule below is gungnir's, read for read: the same pointers, the same reasons. What the two parsers
// word apart is a text that does not parse: each says why in its own words, after the same prefix.

const MAX_API_CONTRACT_BYTES = 1 << 20; // gungnir's MaxAPIContractBytes
const HEALTH_PATH = '/api/healthz';     // and HealthPath
const MAX_OPERATION_ID = 200;           // MaxOperationID: the most characters (runes) of an operationId, as a plan task lists it
const MAX_REF_HOPS = 16;                // maxRefHops: the most $refs one reference is followed through, and the deepest allOf merged
const OPENAPI_METHODS = ['get', 'put', 'post', 'delete', 'options', 'head', 'patch', 'trace'];
const OPENAPI_VERSION_31 = /^3\.1\.[0-9]+$/;
const OPENAPI_ERROR_STATUS = /^[45]([0-9][0-9]|XX)$/;
// An answer key for a range of statuses, in any case: the web realm's contract probe reads only 1XX to 5XX, so a range in
// lower case is refused (gungnir's openAPIRange).
const OPENAPI_RANGE = /^[1-5][xX][xX]$/;
// The operationId the Go realm's authorisation rung takes: an ASCII letter, then ASCII letters and digits.
const OPERATION_ID = /^[A-Za-z][A-Za-z0-9]*$/;
// The characters go-yaml's reader takes; any other is "control characters are not allowed".
const YAML_PRINTABLE = /^[\t\n\r\x20-\x7E\x85\xA0-\uD7FF\uE000-\uFFFD\u{10000}-\u{10FFFF}]*$/u;

let yamlLib; // the yaml package, which verdict loads before it runs the rules of ygg.contract/v1
function yamlParser() { return yamlLib; }

class YAMLRefusal extends Error {} // go-yaml refuses the text; the message says why

// goNode is a node as go-yaml's parser makes it: kind (scalar, mapping, sequence, alias), tag in its short form (a plain
// scalar's resolved, as goResolve resolves it), value (a scalar's text, an alias's anchor, '' for a collection),
// content (a mapping's keys and values in turn, a sequence's items) and, of an alias, its target.
function goNode(kind, tag, value, content = []) { return { kind, tag, value, content, alias: null }; }

const LONG_TAG = 'tag:yaml.org,2002:';
function goShortTag(tag) { return tag.startsWith(LONG_TAG) ? `!!${tag.slice(LONG_TAG.length)}` : tag; }

// An anchor's name as go-yaml's scanner reads it: letters, digits, - and _.
const GO_ANCHOR = /^[0-9A-Za-z_-]+$/;

// goTree turns the document of the yaml package, parsed from text, into goNodes, with each alias's target the node of
// the last anchor of its name before it, as go-yaml's parser finds it. It refuses what go-yaml's parser refuses and
// the yaml package takes: an alias to no anchor before it, an anchor's name of other characters than GO_ANCHOR's, and
// a flow collection that is the value of a key and is followed on its line by a colon (a: [x]: y), which the yaml
// package reads as a key with no name after the collection.
function goTree(doc, text) {
  const Y = yamlParser();
  const anchors = new Map();
  const explicit = (n) => (n.tag && n.tag !== '!' ? goShortTag(n.tag) : '');
  const named = (name) => {
    if (!GO_ANCHOR.test(name)) throw new YAMLRefusal(`the anchor or alias ${name} is named with other characters than letters, digits, - and _`);
    return name;
  };
  const colonAfter = (v) => {
    if (!(Y.isMap(v) || Y.isSeq(v)) || !v.flow || !v.range) return false;
    for (let i = v.range[1]; i < text.length; i++) {
      if (text[i] === ':') return true;
      if (text[i] !== ' ' && text[i] !== '\t') return false;
    }
    return false;
  };
  const build = (n) => {
    let g;
    if (n?.anchor) named(n.anchor);
    if (n === null || n === undefined) g = goNode('scalar', '!!null', '');
    else if (Y.isAlias(n)) {
      g = goNode('alias', '', named(n.source));
      g.alias = anchors.get(n.source) ?? null;
      if (g.alias === null) throw new YAMLRefusal(`unknown anchor '${n.source}' referenced`);
      return g;
    } else if (Y.isScalar(n)) {
      const value = n.source ?? (n.value === null || n.value === undefined ? '' : String(n.value));
      const plain = n.type === undefined || n.type === 'PLAIN';
      g = goNode('scalar', explicit(n) || (!plain ? '!!str' : value === '<<' ? '!!merge' : goResolve('', value).tag), value);
    } else if (Y.isMap(n) || Y.isPair(n)) {
      g = goNode('mapping', explicit(n) || '!!map', '');
      if (n.anchor) anchors.set(n.anchor, g);
      for (const p of Y.isPair(n) ? [n] : n.items) {
        if (colonAfter(p.value)) throw new YAMLRefusal('mapping values are not allowed in this context');
        g.content.push(build(p.key), build(p.value));
      }
      return g;
    } else if (Y.isSeq(n)) {
      g = goNode('sequence', explicit(n) || '!!seq', '');
      if (n.anchor) anchors.set(n.anchor, g);
      for (const item of n.items) g.content.push(build(item));
      return g;
    } else throw new YAMLRefusal('a node of an unknown kind');
    if (n?.anchor) anchors.set(n.anchor, g);
    return g;
  };
  return build(doc.contents);
}

// goDeref is yamlDeref: the node an alias stands for.
function goDeref(n) {
  while (n && n.kind === 'alias') n = n.alias;
  return n ?? null;
}

// goGet is yamlGet: the value of key in the mapping m, its aliases followed, or null. A key is matched by its value
// as go-yaml holds it, an alias's by its anchor's name.
function goGet(m, key) {
  m = goDeref(m);
  if (!m || m.kind !== 'mapping') return null;
  for (let i = 0; i + 1 < m.content.length; i += 2) {
    if (m.content[i].value === key) return goDeref(m.content[i + 1]);
  }
  return null;
}

function goIsString(n) { return n !== null && n.kind === 'scalar' && n.tag === '!!str'; }

// goResolve is go-yaml's resolve(tag, in): the tag a plain scalar resolves to, or, for an explicit tag, a failure when
// the text is not of that tag (fail set). Only the tag is kept: the readers above ask whether a value is a string.
const RESOLVE_MAP = new Map([
  ...['true', 'True', 'TRUE', 'false', 'False', 'FALSE'].map((s) => [s, '!!bool']),
  ...['', '~', 'null', 'Null', 'NULL'].map((s) => [s, '!!null']),
  ...['.nan', '.NaN', '.NAN', '.inf', '.Inf', '.INF', '+.inf', '+.Inf', '+.INF', '-.inf', '-.Inf', '-.INF'].map((s) => [s, '!!float']),
  ['<<', '!!merge'],
]);
const RESOLVABLE = ['', '!!str', '!!bool', '!!int', '!!float', '!!null', '!!timestamp'];
const YAML_STYLE_FLOAT = /^[-+]?(\.[0-9]+|[0-9]+(\.[0-9]*)?)([eE][-+]?[0-9]+)?$/;

function goResolve(tag, text) {
  if (!RESOLVABLE.includes(tag)) return { tag };
  const rtag = goResolveTag(tag, text);
  const ok = tag === '' || tag === rtag || tag === '!!str' || (tag === '!!float' && rtag === '!!int');
  return { tag: rtag, fail: !ok };
}

function goResolveTag(tag, text) {
  const c = text === '' ? 'N' : text[0];
  const hint = c === 'N' ? 'N' : '+-'.includes(c) ? 'S' : c >= '0' && c <= '9' ? 'D' : 'yYnNtTfFoO~'.includes(c) ? 'M' : c === '.' ? '.' : '';
  if (hint === '' || tag === '!!str') return '!!str';
  if (RESOLVE_MAP.has(text)) return RESOLVE_MAP.get(text);
  if (hint === '.') return goParseFloat(text) ? '!!float' : '!!str';
  if (hint === 'D' || hint === 'S') {
    if ((tag === '' || tag === '!!timestamp') && goTimestamp(text)) return '!!timestamp';
    const plain = text.replaceAll('_', '');
    if (goParseInt(plain)) return '!!int';
    if (YAML_STYLE_FLOAT.test(plain) && goParseFloat(plain)) return '!!float';
    for (const [prefix, base] of [['0b', 2], ['0o', 8]]) {
      if (plain.startsWith(prefix) && goParseBase(plain.slice(2), base, false)) return '!!int';
      if (plain.startsWith(`-${prefix}`) && goParseBase(plain.slice(3), base, true)) return '!!int';
    }
  }
  return '!!str';
}

// goParseBase is go-yaml's last reading of a 0b or 0o text, rest being what follows the prefix: Go's
// strconv.ParseInt(rest, base, 64), which takes a sign, then ParseUint(rest, base, 64); or, after a minus before the
// prefix (negative), ParseInt("-" + rest, base, 64).
function goParseBase(rest, base, negative) {
  let sign = '';
  if (!negative && (rest[0] === '+' || rest[0] === '-')) {
    sign = rest[0];
    rest = rest.slice(1);
  }
  if (!(base === 2 ? /^[01]+$/ : /^[0-7]+$/).test(rest)) return false;
  const v = BigInt(`${base === 2 ? '0b' : '0o'}${rest}`);
  if (negative || sign === '-') return v <= 2n ** 63n;
  return v < 2n ** 63n || (sign === '' && v < 2n ** 64n);
}

// goParseInt is whether Go's strconv.ParseInt(s, 0, 64) or ParseUint(s, 0, 64) reads s: a sign (ParseInt only), a base
// prefix (0x, 0b, 0o, or a 0 for octal), its digits, and a value in range. Underscores are already taken out.
function goParseInt(s) {
  const m = /^([+-]?)(0[xX][0-9a-fA-F]+|0[bB][01]+|0[oO][0-7]+|0[0-7]*|[1-9][0-9]*)$/.exec(s);
  if (!m) return false;
  let digits = m[2];
  if (/^0[0-7]+$/.test(digits)) digits = `0o${digits.slice(1)}`;
  const v = BigInt(digits.toLowerCase().replace(/^0([xbo])/, '0$1'));
  if (m[1] === '-') return v <= 2n ** 63n;
  return m[1] === '+' ? v < 2n ** 63n : v < 2n ** 64n;
}

// goParseFloat is whether Go's strconv.ParseFloat(s, 64) reads s, for the texts goResolveTag gives it: a decimal float
// (one that starts with a dot, or that matches YAML_STYLE_FLOAT), underscores only between digits, and no overflow.
function goParseFloat(s) {
  if (!/^[+-]?([0-9_]+\.?[0-9_]*|\.[0-9_]+)([eE][+-]?[0-9_]+)?$/.test(s)) return false;
  if (s.includes('_') && !goUnderscoreOK(s)) return false;
  return Number.isFinite(Number(s.replaceAll('_', '')));
}

// goUnderscoreOK is Go's strconv underscoreOK: an underscore only between digits, or after a base prefix.
function goUnderscoreOK(s) {
  let saw = '^';
  let i = 0;
  if (s[0] === '-' || s[0] === '+') s = s.slice(1);
  let hex = false;
  if (s.length >= 2 && s[0] === '0' && 'bBoOxX'.includes(s[1])) {
    i = 2;
    saw = '0';
    hex = 'xX'.includes(s[1]);
  }
  for (; i < s.length; i++) {
    const ch = s[i];
    if ((ch >= '0' && ch <= '9') || (hex && /[a-fA-F]/.test(ch))) { saw = '0'; continue; }
    if (ch === '_') {
      if (saw !== '0') return false;
      saw = '_';
      continue;
    }
    if (saw === '_') return false;
    saw = '!';
  }
  return saw !== '_';
}

// goTimestamp is go-yaml's parseTimestamp: four digits and a dash, then one of its layouts, as Go's time.Parse reads
// them: 2006-1-2T15:4:5.999999999Z07:00 (a T or a t), 2006-1-2 15:4:5.999999999, or 2006-1-2.
function goTimestamp(s) {
  const m = /^([0-9]{4})-([0-9]{1,2})-([0-9]{1,2})(?:([Tt ])([0-9]{1,2}):([0-9]{1,2}):([0-9]{1,2})(?:[.,][0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})?)?$/.exec(s);
  if (!m) return false;
  const [, y, mo, d, sep, h, mi, se, zone] = m;
  if (sep === ' ' && zone !== undefined) return false;
  if ((sep === 'T' || sep === 't') && zone === undefined) return false;
  const year = Number(y);
  const month = Number(mo);
  const day = Number(d);
  const days = [31, year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0) ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
  if (month < 1 || month > 12 || day < 1 || day > days[month - 1]) return false;
  if (sep !== undefined && (Number(h) > 23 || Number(mi) > 59 || Number(se) > 59)) return false;
  if (zone !== undefined && zone !== 'Z' && (Number(zone.slice(1, 3)) > 24 || Number(zone.slice(4)) > 60)) return false;
  return true;
}

// goDecode is what gungnir's doc.Decode(&plain) refuses as go-yaml decodes the tree into a plain value: a key used
// twice in one mapping (the same kind and value), a key that is a mapping or a sequence, a merge of what is no
// mapping, an alias inside its own anchor, a scalar that is not of its explicit tag, a !!binary that is no base64,
// and too much aliasing (go-yaml's counts of decodes and of decodes under an alias).
function goDecode(root) {
  let decodes = 0;
  let aliased = 0;
  let depth = 0;
  const open = new Set();
  const duplicates = [];
  let mergedFields = null;
  const fail = (why) => { throw new YAMLRefusal(why); };
  const ratio = (n) => (n <= 400000 ? 0.99 : n >= 4000000 ? 0.10 : 0.99 - 0.89 * ((n - 400000) / 3600000));
  const keyOf = (n) => { n = goDeref(n); return n.kind === 'scalar' ? `${n.tag}\0${n.value}` : n; };
  const unmarshal = (n) => {
    decodes++;
    if (depth > 0) aliased++;
    if (aliased > 100 && decodes > 1000 && aliased / decodes > ratio(decodes)) fail('document contains excessive aliasing');
    switch (n.kind) {
      case 'alias': {
        if (open.has(n)) fail(`anchor '${n.value}' value contains itself`);
        open.add(n);
        depth++;
        const good = unmarshal(n.alias);
        depth--;
        open.delete(n);
        return good;
      }
      case 'scalar': {
        if (n.tag === '!!binary') {
          const b64 = n.value.replace(/[\r\n]/g, '');
          if (!/^([A-Za-z0-9+/]{4})*([A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(b64)) fail('!!binary value contains invalid base64 data');
        } else if (goResolve(n.tag, n.value).fail) fail(`cannot decode ${goResolve(n.tag, n.value).tag} \`${n.value}\` as a ${n.tag}`);
        return true;
      }
      case 'sequence':
        for (const item of n.content) unmarshal(item);
        return true;
      default:
        return mapping(n);
    }
  };
  const mapping = (n) => {
    const l = n.content.length;
    let dup = false;
    for (let i = 0; i < l; i += 2) {
      for (let j = i + 2; j < l; j += 2) {
        const a = n.content[i];
        const b = n.content[j];
        if (a.kind === b.kind && a.value === b.value) {
          duplicates.push(`mapping key ${JSON.stringify(b.value)} already defined`);
          dup = true;
        }
      }
    }
    if (dup) return false;
    const fields = mergedFields;
    mergedFields = null;
    let merge = null;
    for (let i = 0; i < l; i += 2) {
      const k = n.content[i];
      if (k.kind === 'scalar' && k.value === '<<' && k.tag === '!!merge') {
        merge = n.content[i + 1];
        continue;
      }
      if (!unmarshal(k)) continue;
      if (fields !== null) {
        if (fields.has(keyOf(k))) continue;
        fields.add(keyOf(k));
      }
      const kd = goDeref(k);
      if (kd.kind === 'mapping' || kd.kind === 'sequence') fail('invalid map key');
      unmarshal(n.content[i + 1]);
    }
    mergedFields = fields;
    if (merge !== null) {
      if (mergedFields === null) {
        mergedFields = new Set();
        for (let i = 0; i < l; i += 2) {
          if (unmarshal(n.content[i])) mergedFields.add(keyOf(n.content[i]));
        }
      }
      const wantMap = () => fail('map merge requires map or sequence of maps as the value');
      if (merge.kind === 'mapping') unmarshal(merge);
      else if (merge.kind === 'alias') {
        if (merge.alias.kind !== 'mapping') wantMap();
        unmarshal(merge);
      } else if (merge.kind === 'sequence') {
        for (const m of merge.content) {
          if (m.kind === 'alias' ? m.alias.kind !== 'mapping' : m.kind !== 'mapping') wantMap();
          unmarshal(m);
        }
      } else wantMap();
      mergedFields = fields;
    }
    return true;
  };
  unmarshal(root);
  if (duplicates.length > 0) fail(`unmarshal errors: ${duplicates.join('; ')}`);
}

// readYAML reads the text as go-yaml does in gungnir's read: one document, or the problem, worded as gungnir words it.
function readYAML(text, fail) {
  if (!YAML_PRINTABLE.test(text)) {
    fail('/openapi', 'the document does not parse as YAML: control characters are not allowed');
    return null;
  }
  // go-yaml breaks a line at CR, CRLF, NEL, LS and PS too, and reads each as \n.
  const lines = text.replace(/\r\n?|[\x85\u2028\u2029]/g, '\n');
  const scan = goScan(lines);
  if (scan.error !== undefined) {
    fail('/openapi', `the document does not parse as YAML: ${scan.error}`);
    return null;
  }
  const source = scan.text;
  let docs;
  try {
    docs = yamlParser().parseAllDocuments(source, { uniqueKeys: false, merge: false, strict: true });
  } catch (e) {
    fail('/openapi', `the document does not parse as YAML: ${oneLine(e.message)}`);
    return null;
  }
  if (docs.length === 0) {
    fail('/openapi', 'the document is empty');
    return null;
  }
  if (docs[0].errors.length > 0) {
    fail('/openapi', `the document does not parse as YAML: ${oneLine(docs[0].errors[0].message.split('\n')[0].replace(/:$/, ''))}`);
    return null;
  }
  let root;
  try {
    root = goTree(docs[0], source);
    if (docs.length > 1) {
      fail('/openapi', 'the text holds more than one YAML document');
      return null;
    }
    goDecode(root);
  } catch (e) {
    if (!(e instanceof YAMLRefusal) && !(e instanceof RangeError)) throw e;
    fail('/openapi', `the document does not parse as YAML: ${oneLine(e instanceof RangeError ? 'it is nested too deep' : e.message)}`);
    return null;
  }
  return goDeref(root);
}

function oneLine(s) { return fields(s).join(' '); }

// The escapes of a double-quoted scalar that go-yaml's scanner reads (YAML 1.1's set, with \' and without \/), and
// the hex digits of \x, \u and \U.
const GO_ESCAPES = new Set(['0', 'a', 'b', 't', '\t', 'n', 'v', 'f', 'r', 'e', ' ', '"', "'", '\\', 'N', '_', 'L', 'P', '\n']);
const GO_HEX = { x: 2, u: 4, U: 8 };
// A tag as go-yaml v3's scanner reads it: verbatim (!<uri>), or a handle (!, !! or !name!) and URI characters, among
// them , [ and ], which the yaml package's lexer leaves out of a tag.
const GO_TAG = /^!(?:<([0-9A-Za-z_\-;/?:@&=+$,.!~*'()[\]%]*)>|(?:([0-9A-Za-z_-]*)!)?([0-9A-Za-z_\-;/?:@&=+$,.!~*'()[\]%]*))/;
// A %TAG directive's handle (!, !! or !name!) and prefix, as go-yaml's scanner reads them.
const GO_TAG_DIRECTIVE = /^[ \t]+(!(?:[0-9A-Za-z_-]*!)?)[ \t]+([0-9A-Za-z_\-;/?:@&=+$,.!~*'()[\]%]+)(?:[ \t]+(?:#.*)?)?$/;
// The yaml package's lexer marks where a document and a scalar start, and where a flow collection ends, with these;
// they hold no source.
const LEX_MARKS = new Set(['\x02', '\x18', '\x1f']);
// A token that ends a node, or the properties of an empty one, after which a colon may close a simple key.
const NODE_ENDS = new Set(['plain', 'single-quoted-scalar', 'double-quoted-scalar', 'alias', 'flow-map-end', 'flow-seq-end', 'anchor', 'tag']);

// goScan reads text, its line breaks already \n, as go-yaml v3's scanner does where the yaml package's lexer reads
// otherwise. It returns { text, error }: the text that the yaml package reads as go-yaml does, and the scanner's
// refusal if there is one. The text writes out verbatim each tag that go-yaml reads on into a comma or a bracket
// ([!!str, x] is x tagged !!str,), and drops the backslash of each \' in a double-quoted scalar, which go-yaml reads
// as ' and the yaml package refuses. It keeps the scanner's state that
// its refusals depend on:
//   - flow: how deep in flow collections; explicit: per flow entry, whether a ? opened it;
//   - allowed: simple_key_allowed, true at a line's start and after -, ? and a : that closes no key, in the block
//     context; a tab where it is true cannot start a token;
//   - indents: the block indentation; a tab left of it in the blanks after a plain scalar violates indentation;
//   - keys: per flow level, where the scanner saved its simple key: the start of a node (its anchor or tag first)
//     begun where a simple key is allowed. A colon after a node closes that key only on its line and within 1024
//     characters, and in a flow collection a colon that closes no key and follows no ? is refused;
//   - questions: the columns of the block ?s that no : has answered yet; in the block context a : that closes no key
//     answers one in its column, or go-yaml's parser finds no key (a: b followed by : c);
//   - emptyKey: a ? in a flow sequence; go-yaml's parser refuses one that a :, a comma or the end follows ([? : x]),
//     as it reads past that token.
// Directives: %YAML 1.1 once, %TAG once per handle, no other. In a flow collection go-yaml reads a : or a ? where a
// token starts as an indicator (an edit puts a space after it), a ? inside a plain scalar as one that ends it, and a
// colon that a plain scalar runs into, followed by a flow indicator (a:, or a:]), as the scalar's last character (an
// edit quotes it). Edits also make the yaml package read what go-yaml reads and it refuses: a comment glued to what
// precedes it gets a space ([a]# c), a - alone in a flow collection is quoted ([-]), and a line of a flow collection
// or a quoted scalar that the yaml package finds too little indented is indented, as go-yaml reads one at column 0
// there; the scan then starts again on the indented text.
function goScan(original) {
  const tagged = goTags(original);
  if (tagged.error !== undefined) return { text: original, error: tagged.error };
  let text = tagged.text;
  let scanned = 0;
  for (let reindents = 0; ; reindents++) {
    scanned += text.length;
    const r = goScanOnce(text);
    if (r.reindent === undefined) return r;
    if (reindents === MAX_REINDENTS || scanned + text.length > MAX_RESCANNED) {
      return { text, error: 'too many lines of flow collections or quoted scalars are continued at column 0; indent them' };
    }
    const start = text.lastIndexOf('\n', r.reindent - 1) + 1;
    const blanks = /^[ \t]*/.exec(text.slice(start))[0];
    // The line's blanks go: go-yaml reads past them in a flow collection and a quoted scalar, and a tab among them
    // left of the indentation of a plain scalar that the line continues violates it.
    if (r.least !== undefined && blanks.slice(0, r.least).includes('\t')) {
      return { text, error: `line ${text.slice(0, start).split('\n').length}: found a tab character that violates indentation` };
    }
    text = text.slice(0, start) + ' '.repeat(r.spaces) + text.slice(start + blanks.length);
  }
}

// The most lines continued at column 0 that goScan indents before it gives up, and the most text it scans in all: each
// line indented is a scan of the whole text again, so a large text gets fewer (a text of 1 MiB, 3).
const MAX_REINDENTS = 100;
const MAX_RESCANNED = 4 << 20;

// goScanOnce is one scan of goScan. It returns { reindent, spaces, least } when the yaml package's lexer ends a flow
// collection or a quoted scalar at a line too little indented, which go-yaml reads on: an offset on that line, the
// spaces to put at its start, and, when the line continues a plain scalar, that scalar's least indentation.
function goScanOnce(text) {
  const Y = yamlParser();
  // Each look at the text is linear in what it reads, or a lookup: a document of 4 MiB has as many tokens, edits and
  // blanks, and a scan from each back to its line's start, or a rebuild of the text for each edit, is quadratic.
  // edited applies the edits in one pass; an insertion goes before a deletion at the same offset.
  const edited = () => {
    const pieces = [];
    let from = 0;
    for (const e of [...edits].sort((a, b) => a.at - b.at || (a.end - a.at) - (b.end - b.at))) {
      pieces.push(text.slice(from, e.at), e.text);
      from = e.end;
    }
    pieces.push(text.slice(from));
    return pieces.join('');
  };
  // closed says whether a quoted token ends with its quote: one that no backslash escapes ("), one not doubled (').
  const closed = (tok) => {
    if (tok.length < 2 || tok.at(-1) !== tok[0]) return false;
    let i = tok.length - 2;
    if (tok[0] === '"') {
      while (i > 0 && tok[i] === '\\') i--;
      return (tok.length - 2 - i) % 2 === 0;
    }
    while (i > 0 && tok[i] === "'") i--;
    return (tok.length - 2 - i) % 2 === 0;
  };
  // breaks: the offset of each \n; pairs[i]: the surrogate pairs before offset i, so that runes(a, b) is a lookup.
  const breaks = [];
  const pairs = new Int32Array(text.length + 1);
  for (let i = 0; i < text.length; i++) {
    if (text.charCodeAt(i) === 10) breaks.push(i);
    const low = i > 0 && (text.charCodeAt(i) & 0xFC00) === 0xDC00 && (text.charCodeAt(i - 1) & 0xFC00) === 0xD800;
    pairs[i + 1] = pairs[i] + (low ? 1 : 0);
  }
  const lineOf = (at) => { // the breaks before at: the line of at, from 0
    let lo = 0;
    let hi = breaks.length;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (breaks[mid] < at) lo = mid + 1;
      else hi = mid;
    }
    return lo;
  };
  const col = (at) => {
    const l = lineOf(at);
    return at - (l === 0 ? 0 : breaks[l - 1] + 1);
  };
  const sameLine = (a, b) => lineOf(a) === lineOf(b);
  const runes = (a, b) => b - a - (pairs[b] - pairs[a]);
  const refuse = (error, at) => ({ error: `line ${lineOf(at) + 1}: ${error}`, text: edited() });
  const edits = [];
  let pos = 0;
  let flow = 0;
  let allowed = true;
  let indents = [-1];
  // blocks: the kind of each block collection of indents, map or seq; indentless: the column of a sequence written at
  // its key's indentation (a:\n- b), which go-yaml takes there and nowhere else in a mapping.
  let blocks = [null];
  let indentless = null;
  const explicit = [];
  const keys = [null];
  const kinds = [];
  let emptyKey = false;
  let questions = [];
  let tail = null; // the blanks after a plain scalar: { indent, broken }
  let mark = false;
  let body = false;
  let prev = null;
  let version = false;
  let directive = false;
  const handles = new Map();
  const unroll = (c) => {
    if (flow > 0) return;
    while (indents.at(-1) > c) {
      indents.pop();
      blocks.pop();
    }
    while (questions.length > 0 && questions.at(-1) > c) questions.pop(); // questions run in column order
    if (indentless > indents.at(-1)) indentless = null;
  };
  const roll = (c, kind) => {
    if (flow === 0 && indents.at(-1) < c) {
      indents.push(c);
      blocks.push(kind);
    }
  };
  // required: a simple key saved at the block indentation, which must be closed by a colon on its line.
  let required = null;
  const save = (at) => {
    if (!allowed) return;
    keys[keys.length - 1] = at;
    if (flow === 0 && col(at) === indents.at(-1)) {
      required = at;
      if (indentless === col(at)) indentless = null;
    }
  };
  const drop = () => {
    keys[keys.length - 1] = null;
    if (flow === 0) required = null;
  };
  let glued = -1; // where a colon that go-yaml reads into the plain scalar before it stands
  // question and colon read a ? and a : indicator at offset at; each returns a refusal or null.
  const question = (at) => {
    unroll(col(at));
    drop();
    if (flow === 0) {
      roll(col(at), 'map');
      questions.push(col(at));
      allowed = true;
    } else {
      explicit[explicit.length - 1] = true;
      emptyKey = kinds.at(-1) === 'seq';
      allowed = false;
    }
    return null;
  };
  const colon = (at) => {
    unroll(col(at));
    if (emptyKey) return "did not find expected ',' or ']'";
    const k = keys.at(-1);
    const key = k !== null && prev !== null && NODE_ENDS.has(prev.type) && sameLine(k, at) && runes(k, at) <= 1024;
    drop();
    if (flow > 0 && !key && !explicit.at(-1)) {
      // After a node that is no key (on another line, or 1024 characters back) go-yaml's parser wants the entry to end.
      return prev !== null && NODE_ENDS.has(prev.type) ? `did not find expected ',' or '${kinds.at(-1) === 'seq' ? ']' : '}'}'` : 'did not find expected node content';
    }
    if (flow === 0 && !key) {
      const q = questions.lastIndexOf(col(at));
      if (q < 0) return 'did not find expected key';
      questions.splice(q);
    }
    if (key) {
      roll(col(k), 'map');
      if (flow === 0) {
        const c = col(k);
        let i = questions.length;
        while (i > 0 && questions[i - 1] > c) i--;
        let j = i;
        while (j > 0 && questions[j - 1] === c) j--;
        if (j < i) questions.splice(j, i - j);
      }
      allowed = false;
    } else {
      roll(col(at), 'map');
      allowed = flow === 0;
    }
    return null;
  };
  for (const tok of new Y.Lexer().lex(text)) {
    if (LEX_MARKS.has(tok)) {
      if (tok === '\x1f') mark = true;
      if (tok === '\x18' && flow > 0) return { reindent: pos, spaces: indents.at(-1) + 2, least: tail?.indent };
      continue;
    }
    const start = pos;
    pos += tok.length;
    const end = pos;
    let type = Y.CST.tokenType(tok);
    if (mark && body) {
      mark = body = false;
      allowed = true; // a block scalar ends at a line's start
      continue;
    }
    if (tok === '') continue;
    if (mark) {
      mark = false;
      if (type === null) type = 'plain';
    }
    if (type === 'map-value-ind' && start === glued) continue;
    if (required !== null && type !== 'space' && type !== 'newline' && type !== 'comment' && (!sameLine(required, start) || runes(required, start) > 1024)) {
      return refuse("could not find expected ':'", required);
    }
    if (emptyKey && type !== 'space' && type !== 'newline' && type !== 'comment') {
      if (type === 'comma' || type === 'flow-seq-end') return refuse("did not find expected ',' or ']'", start);
      if (type !== 'map-value-ind') emptyKey = false;
    }
    if ((type === 'double-quoted-scalar' || type === 'single-quoted-scalar') && !closed(tok) && text[end] === '\n') {
      return { reindent: end + 1, spaces: indents.at(-1) + 2 };
    }
    if (tail && type !== 'space' && type !== 'newline') {
      if (tail.broken) allowed = true;
      tail = null;
    }
    switch (type) {
      case 'space':
        if (tail) {
          const c = col(start); // a space token holds no line break
          for (let i = 0; i < tok.length; i++) {
            if (tok[i] === '\t' && tail.broken && c + i < tail.indent) return refuse('found a tab character that violates indentation', start);
          }
        } else if (flow === 0 && allowed && tok.includes('\t')) return refuse('found character that cannot start any token', start);
        continue;
      case 'newline':
        if (tail) tail.broken = true;
        else if (directive) directive = false; // a directive's scanner reads its line break itself
        else if (flow === 0) allowed = true;
        continue;
      case 'comment':
        if (start > 0 && !' \t\n'.includes(text[start - 1])) edits.push({ at: start, end: start, text: ' ' });
        continue;
      case 'byte-order-mark':
        continue;
      case 'directive-line': {
        const [, name, rest] = /^%(\S*)(.*)$/s.exec(tok);
        if (name === 'YAML') {
          if (version) return refuse('found duplicate %YAML directive', start);
          version = true;
          const v = /^[ \t]+([0-9]{1,9})\.([0-9]{1,9})[ \t]*(?:#.*)?$/.exec(rest);
          if (!v) return refuse('found a %YAML directive with no version', start);
          if (Number(v[1]) !== 1 || Number(v[2]) !== 1) return refuse('found incompatible YAML document', start);
        } else if (name === 'TAG') {
          const tag = GO_TAG_DIRECTIVE.exec(rest);
          if (!tag || /%(?![0-9A-Fa-f]{2})/.test(tag[2])) return refuse('found a %TAG directive that is not a handle and a prefix', start);
          const handle = tag[1];
          if (handles.has(handle)) return refuse('found duplicate %TAG directive', start);
          handles.set(handle, tag[2]);
        } else return refuse('found unknown directive name', start);
        directive = true;
        allowed = false;
        break;
      }
      case 'doc-start':
      case 'doc-end':
        indents = [-1];
        blocks = [null];
        indentless = null;
        keys.splice(0, keys.length, null);
        required = null;
        questions = [];
        allowed = false;
        if (type === 'doc-end') { // the directives before a document hold for it, up to its end
          version = false;
          handles.clear();
        }
        break;
      case 'plain': {
        let at = start;
        while (flow > 0 && (text[at] === ':' || text[at] === '?') && at + 1 < end) {
          const why = text[at] === ':' ? colon(at) : question(at);
          if (why !== null) return refuse(why, at);
          edits.push({ at: at + 1, end: at + 1, text: ' ' });
          prev = { type: text[at] === ':' ? 'map-value-ind' : 'explicit-key-ind', start: at, end: at + 1 };
          at++;
        }
        emptyKey = false;
        const value = text.slice(at, end);
        unroll(col(at));
        if (flow > 0 && value.includes('?')) return refuse('found a ? in a plain scalar of a flow collection', at + value.indexOf('?'));
        if (flow > 0 && text[end] === ':' && ',[]{}'.includes(text[end + 1] ?? '')) {
          if (value.includes('\n')) return refuse('found a plain scalar of more than one line that runs into a colon', at);
          edits.push({ at, end: end + 1, text: `'${value.replaceAll("'", "''")}:'` });
          glued = end;
        }
        const least = indents.at(-1) + 1;
        for (let i = value.indexOf('\n'); i >= 0; i = value.indexOf('\n', i + 1)) {
          for (let j = i + 1; j < value.length && (value[j] === ' ' || value[j] === '\t'); j++) {
            if (value[j] === '\t' && j - i - 1 < least) return refuse('found a tab character that violates indentation', at + j);
          }
        }
        save(at);
        tail = { indent: least, broken: value.includes('\n') };
        allowed = false;
        break;
      }
      case 'double-quoted-scalar':
        for (let i = 1; i < tok.length - 1; i++) {
          if (tok[i] !== '\\') continue;
          const c = tok[i + 1];
          const n = GO_HEX[c];
          if (n !== undefined) {
            const hex = tok.slice(i + 2, i + 2 + n);
            if (hex.length !== n || !/^[0-9A-Fa-f]*$/.test(hex)) return refuse('did not find expected hexdecimal number', start);
            const v = parseInt(hex, 16);
            if ((v >= 0xD800 && v <= 0xDFFF) || v > 0x10FFFF) return refuse('found invalid Unicode character escape code', start);
            i += 1 + n;
            continue;
          }
          if (!GO_ESCAPES.has(c)) return refuse('found unknown escape character', start);
          if (c === "'") edits.push({ at: start + i, end: start + i + 1, text: '' });
          i++;
        }
      // falls through
      case 'single-quoted-scalar':
      case 'alias':
        unroll(col(start));
        save(start);
        allowed = false;
        break;
      case 'anchor':
      case 'tag':
        unroll(col(start));
        save(start);
        allowed = false;
        break;
      case 'block-scalar-header':
        unroll(col(start));
        body = true;
        drop();
        allowed = false;
        break;
      case 'seq-item-ind':
        if (flow > 0 && ',[]{}'.includes(text[end] ?? '')) { // go-yaml reads [-] as the plain scalar -
          edits.push({ at: start, end, text: "'-'" });
          save(start);
          allowed = false;
          type = 'plain';
          break;
        }
        unroll(col(start));
        if (flow === 0 && blocks.at(-1) === 'map' && indents.at(-1) === col(start)) {
          if (indentless !== col(start) && !['map-value-ind', 'anchor', 'tag'].includes(prev?.type)) return refuse('did not find expected key', start);
          indentless = col(start);
        }
        roll(col(start), 'seq');
        drop();
        allowed = true;
        break;
      case 'explicit-key-ind':
        question(start);
        break;
      case 'map-value-ind': {
        const why = colon(start);
        if (why !== null) return refuse(why, start);
        break;
      }
      case 'flow-map-start':
      case 'flow-seq-start':
        unroll(col(start));
        save(start);
        keys.push(null);
        kinds.push(type === 'flow-map-start' ? 'map' : 'seq');
        flow++;
        explicit.push(false);
        allowed = true;
        break;
      case 'flow-map-end':
      case 'flow-seq-end':
        if (flow > 0) flow--;
        explicit.pop();
        kinds.pop();
        if (keys.length > 1) keys.pop();
        allowed = false;
        break;
      case 'comma':
        if (explicit.length > 0) explicit[explicit.length - 1] = false;
        drop();
        allowed = true;
        break;
      default:
        break;
    }
    prev = { type, start, end };
  }
  if (required !== null) return refuse("could not find expected ':'", required);
  return { text: edited() };
}

// goTags writes out verbatim (!<uri>) each tag of the text that go-yaml's scanner reads further than the yaml
// package's lexer, into a comma or a bracket, with the URI go-yaml resolves it to, and ends with a space each anchor
// and alias name that the lexer reads further. It refuses what go-yaml's scanner refuses of them: a tag not followed
// by a blank, one with a %-escape (the yaml package reads those otherwise), a handle that no %TAG directive names, and
// a name that is empty or ended by another character.
function goTags(text) {
  const Y = yamlParser();
  const handles = new Map();
  const line = (at) => text.slice(0, at).split('\n').length;
  let pos = 0;
  let out = '';
  let from = 0;
  for (const tok of new Y.Lexer().lex(text)) {
    if (LEX_MARKS.has(tok)) continue;
    const start = pos;
    pos += tok.length;
    if (start < from) continue;
    const type = Y.CST.tokenType(tok);
    if (type === 'doc-end') handles.clear();
    if (type === 'directive-line') {
      const tag = /^%TAG/.test(tok) ? GO_TAG_DIRECTIVE.exec(tok.slice(4)) : null;
      if (tag) handles.set(tag[1], tag[2]);
    }
    if (type === 'anchor' || type === 'alias') {
      // go-yaml's name is letters, digits, - and _, ended by a blank or one of ?:,]}%@`; the yaml package's lexer
      // reads on ({&a: b} is an anchor a on an empty key), so a space ends the name for it too.
      const name = /^[&*][0-9A-Za-z_-]*/.exec(tok)[0];
      const end = start + name.length;
      if (name.length === 1 || (end < text.length && !' \t\n?:,]}%@`'.includes(text[end]))) {
        return { error: `line ${line(start)}: did not find expected alphabetic or numeric character` };
      }
      if (end < pos) {
        out += text.slice(from, end) + ' ';
        from = end;
      }
      continue;
    }
    if (type !== 'tag') continue;
    const m = GO_TAG.exec(text.slice(start));
    const end = start + m[0].length;
    if (end < text.length && !' \t\n'.includes(text[end])) return { error: `line ${line(start)}: did not find expected whitespace or line break` };
    if (m[0].includes('%')) return { error: `line ${line(start)}: found a tag with a %-escape` };
    if (end === pos) continue;
    let uri = m[1];
    if (uri === undefined) {
      const handle = m[2] === undefined ? '!' : `!${m[2]}!`;
      const prefix = handles.get(handle) ?? { '!': '!', '!!': 'tag:yaml.org,2002:' }[handle];
      if (prefix === undefined) return { error: `line ${line(start)}: found undefined tag handle` };
      uri = prefix + m[3];
    }
    out += text.slice(from, start) + `!<${uri}>`;
    from = end;
  }
  return { text: out + text.slice(from) };
}

// contractRules is APIContract.Check: a blocked answer is not read; the text is read as gungnir's Operations reads it.
function contractRules(d) {
  if (d.blocked !== undefined) return [];
  const problems = [];
  const fail = (at, why) => problems.push(`${at}: ${why}`);
  readContract((d.openapi ?? '').replace(HALF_PAIR, '\uFFFD'), fail); // as Go's JSON decoder reads half a pair
  return problems;
}

// readContract reads the text as gungnir's APIContract.Operations does, says each problem to fail, and returns the
// operation ids it read, in the document's order: the ids of a contract it finds no problem in.
function readContract(text, fail) {
  const at = '/openapi';
  const ids = [];
  const bytes = Buffer.byteLength(text, 'utf8');
  if (bytes > MAX_API_CONTRACT_BYTES) {
    fail(at, `the text is ${bytes} bytes; the most is ${MAX_API_CONTRACT_BYTES}`);
    return ids;
  }
  const root = readYAML(text, fail);
  if (root === null) return ids;
  // A merge key is refused before any rule reads the document: a rule would read the mapping without what the merge
  // brings in, and the realms' checks may read it otherwise.
  let merges = false;
  mergeKeys(root, at, [], (where, why) => {
    merges = true;
    fail(where, why);
  });
  if (merges) return ids;
  if (root.kind !== 'mapping') {
    fail(at, 'the document is not a mapping of OpenAPI fields');
    return ids;
  }
  const version = goGet(root, 'openapi');
  if (version === null) fail(at, 'the document has no openapi; write openapi: 3.1.0');
  else if (version.kind !== 'scalar' || !OPENAPI_VERSION_31.test(version.value)) {
    fail(`${at}/openapi`, `the version is ${version.kind === 'scalar' ? version.value : 'not a scalar'}; the contract is OpenAPI 3.1 (3.1.x)`);
  }
  const info = goGet(root, 'info');
  if (info === null) fail(at, 'the document has no info');
  else if (info.kind !== 'mapping') fail(`${at}/info`, 'is not a mapping');
  const paths = goGet(root, 'paths');
  if (paths === null) {
    fail(at, 'the document has no paths');
    return ids;
  }
  if (paths.kind !== 'mapping') {
    fail(`${at}/paths`, 'is not a mapping of paths');
    return ids;
  }
  const ref = refReader(root);
  const owner = new Map();
  const byTestName = new Map(); // each id by the name the Go realm gives its test: two ids apart only by the case of their first letter name one
  let health = false;
  for (let i = 0; i + 1 < paths.content.length; i += 2) {
    const p = paths.content[i].value;
    const pat = `${at}/paths/${esc(p)}`;
    if (!p.startsWith('/api/')) fail(pat, `the path ${p} is outside /api/; every path of the contract starts with /api/`);
    const item = goDeref(paths.content[i + 1]);
    const itemRef = goGet(item, '$ref');
    if (itemRef !== null) {
      fail(pat, `the path item of ${p} is a $ref to ${itemRef.kind === 'scalar' ? itemRef.value : 'not a scalar'}; write the path item in place, so that the realm's checks can read its routes`);
      continue;
    }
    if (item === null || item.kind !== 'mapping') {
      fail(pat, 'the path item is not a mapping');
      continue;
    }
    for (let j = 0; j + 1 < item.content.length; j += 2) {
      const key = item.content[j].value;
      if (!OPENAPI_METHODS.includes(key)) continue;
      const op = goDeref(item.content[j + 1]);
      const oat = `${pat}/${key}`;
      const method = key.toUpperCase();
      if (op === null || op.kind !== 'mapping') {
        fail(oat, `the operation ${method} ${p} is not a mapping`);
        continue;
      }
      if (key === 'get' && p === HEALTH_PATH) health = true;
      const id = goGet(op, 'operationId');
      if (id === null || id.kind !== 'scalar' || blank(id.value)) fail(oat, `the operation ${method} ${p} has no operationId`);
      else if (GO_EDGE_SPACE.test(id.value)) fail(`${oat}/operationId`, `the operationId ${goQuote(id.value)} has spaces around it`);
      else if ([...id.value].length > MAX_OPERATION_ID) fail(`${oat}/operationId`, `the operationId is ${[...id.value].length} characters; the most is ${MAX_OPERATION_ID}, as a plan task lists it`);
      else if (!OPERATION_ID.test(id.value)) fail(`${oat}/operationId`, `the operationId ${id.value} is not a letter then letters and digits; write it in camelCase, such as listGalleries`);
      else if (owner.has(id.value)) {
        const first = owner.get(id.value);
        fail(`${oat}/operationId`, `the operationId ${id.value} is used twice: by ${first.method} ${first.path} and by ${method} ${p}`);
      } else if (byTestName.has(testName(id.value))) {
        const first = byTestName.get(testName(id.value));
        fail(`${oat}/operationId`, `the operationId ${id.value} differs from ${first.id} (${first.method} ${first.path}) only in the case of its first letter; ` +
          `the realm names one test after both (TestCrossTenant${testName(id.value)}), so rename one`);
      } else {
        owner.set(id.value, { method, path: p });
        byTestName.set(testName(id.value), { id: id.value, method, path: p });
        ids.push(id.value);
      }
      errorAnswers(ref, op, oat, `${method} ${p}`, fail);
    }
  }
  if (!health) fail(`${at}/paths`, `the operation GET ${HEALTH_PATH} is missing; the contract keeps the API template's health route`);
  return ids;
}

// mergeKeys refuses each mapping under n, n included, that holds a YAML merge key (<<): at, the JSON pointer of n, and
// segs, its segments under the document, name the place. An alias is not followed: its anchor is read where it is written.
function mergeKeys(n, at, segs, fail) {
  if (n === null) return;
  if (n.kind === 'sequence') {
    n.content.forEach((v, i) => mergeKeys(v, `${at}/${i}`, [...segs, String(i)], fail));
  } else if (n.kind === 'mapping') {
    for (let i = 0; i + 1 < n.content.length; i += 2) {
      const k = n.content[i];
      if (k.kind === 'scalar' && k.tag === '!!merge') {
        let what = 'the mapping';
        if (segs.length === 2 && segs[0] === 'paths') what = `the path item of ${segs[1]}`;
        else if (segs.length === 3 && segs[0] === 'paths' && OPENAPI_METHODS.includes(segs[2])) what = `the operation ${segs[2].toUpperCase()} ${segs[1]}`;
        fail(at, `${what} holds a YAML merge key (<<); write it in place, so that the realm's checks read what it holds`);
        continue;
      }
      mergeKeys(n.content[i + 1], `${at}/${esc(k.value)}`, [...segs, k.value], fail);
    }
  }
}

// testName is an operationId with its first letter in upper case, as the Go realm's authorisation rung names its test.
// The id is ASCII.
function testName(id) { return id[0].toUpperCase() + id.slice(1); }

// errorAnswers checks the answers of the operation at oat: there is at least one, a range is written in upper case,
// and each error answer has a reason code in its body: a 4XX or 5XX answer, and a default answer that has content or
// cannot be read.
function errorAnswers(ref, op, oat, name, fail) {
  const responses = goGet(op, 'responses');
  const none = `the operation ${name} has no responses; declare each answer it gives, as the realm's checks read them`;
  if (responses === null) {
    fail(oat, none);
    return;
  }
  if (responses.kind !== 'mapping') {
    fail(`${oat}/responses`, 'is not a mapping of answers');
    return;
  }
  if (responses.content.length === 0) {
    fail(`${oat}/responses`, none);
    return;
  }
  for (let i = 0; i + 1 < responses.content.length; i += 2) {
    const status = responses.content[i].value;
    if (OPENAPI_RANGE.test(status) && status !== status.toUpperCase()) {
      fail(`${oat}/responses/${esc(status)}`, `the answer ${status} of ${name} is a range in lower case; write ${status.toUpperCase()}, as the realm's checks read it`);
      continue;
    }
    const [answer, cannot] = ref.follow(responses.content[i + 1]);
    if (!OPENAPI_ERROR_STATUS.test(status) && !(status === 'default' && (cannot !== '' || goGet(answer, 'content') !== null))) continue;
    const why = cannot !== '' ? cannot : noReason(ref, answer);
    if (why !== '') fail(`${oat}/responses/${esc(status)}`, `the error answer ${status} of ${name} has no reason code: ${why}`);
  }
}

// noReason says why an error answer's body has no reason code, or '' when every body has one.
function noReason(ref, answer) {
  const content = goGet(answer, 'content');
  if (content === null || content.kind !== 'mapping' || content.content.length === 0) return 'it has no content';
  for (let i = 0; i + 1 < content.content.length; i += 2) {
    const media = content.content[i].value;
    const s = goGet(content.content[i + 1], 'schema');
    if (s === null) return `${media} has no schema`;
    const [schema, why] = ref.follow(s);
    if (why !== '') return why;
    const choices = { seen: false };
    if (!hasReason(ref, schema, 0, choices)) {
      return `the schema of ${media} has no required string property whose values are listed with enum or const` +
        (choices.seen ? '; put the reason code in properties and required, not inside oneOf or anyOf' : '');
    }
  }
  return '';
}

// hasReason tells whether the object schema s requires a reason code: a string property whose values are listed,
// directly, or in a required object property when depth is 0. It sets choices.seen when it passes over a oneOf or anyOf.
function hasReason(ref, s, depth, choices) {
  const shape = { required: [], props: [], choices: false, merged: new Set() };
  mergeShape(ref, s, shape, 0);
  choices.seen ||= shape.choices;
  for (const name of shape.required) {
    for (const p of shape.props) {
      const def = goGet(p, name);
      if (def === null) continue;
      const [schema, why] = ref.follow(def);
      if (schema === null || why !== '') continue;
      if (isReasonCode(schema) || (depth === 0 && hasReason(ref, schema, 1, choices))) return true;
    }
  }
  return false;
}

// mergeShape adds the schema s to the shape: its required names, its properties, and each member of its allOf, through
// its $ref. A schema already merged is skipped, so a cycle or a member listed many times costs one visit.
function mergeShape(ref, s, shape, depth) {
  if (s === null || depth > MAX_REF_HOPS || shape.merged.has(s)) return;
  shape.merged.add(s);
  const req = goGet(s, 'required');
  if (req !== null && req.kind === 'sequence') for (const n of req.content) shape.required.push(goDeref(n).value);
  const props = goGet(s, 'properties');
  if (props !== null && props.kind === 'mapping') shape.props.push(props);
  if (goGet(s, 'oneOf') !== null || goGet(s, 'anyOf') !== null) shape.choices = true;
  const all = goGet(s, 'allOf');
  if (all !== null && all.kind === 'sequence') {
    for (const m of all.content) {
      const [member, why] = ref.follow(m);
      if (why === '') mergeShape(ref, member, shape, depth + 1);
    }
  }
}

// isReasonCode tells whether the schema p is a string whose values are listed: a string const, or an enum of strings.
// Its type, if it says one, is string or a list that holds string.
function isReasonCode(p) {
  const t = goGet(p, 'type');
  if (t !== null && !(t.kind === 'scalar' && t.value === 'string') &&
    !(t.kind === 'sequence' && t.content.some((v) => goDeref(v).value === 'string'))) return false;
  const c = goGet(p, 'const');
  if (c !== null) return goIsString(c);
  const e = goGet(p, 'enum');
  return e !== null && e.kind === 'sequence' && e.content.length > 0 && e.content.every((v) => goIsString(goDeref(v)));
}

// refReader follows the local $refs of the document root: follow returns [node, ''] or [null, why].
function refReader(root) {
  const pointer = (p) => {
    let n = root;
    if (p === '') return n;
    for (const seg of p.slice(1).split('/')) {
      n = goGet(n, seg.replaceAll('~1', '/').replaceAll('~0', '~'));
      if (n === null) return null;
    }
    return n;
  };
  const follow = (n) => {
    n = goDeref(n);
    let first = '';
    for (let hop = 0; hop < MAX_REF_HOPS; hop++) {
      const ref = goGet(n, '$ref');
      if (ref === null) return [n, ''];
      if (first === '') first = ref.value;
      const target = ref.value.startsWith('#') ? ref.value.slice(1) : null;
      if (target === null || (target !== '' && !target.startsWith('/'))) return [null, `the $ref ${ref.value} is not in this document`];
      n = pointer(target);
      if (n === null) return [null, `the $ref ${ref.value} is not in this document`];
    }
    return [null, `the $ref ${first} goes round in a circle`];
  };
  return { follow };
}

// ---- ygg.scenarios/v1: gungnir's subset reader (schema/scenarios.go, schema/scenario_steps.go) ----
// A port of gungnir's reader of the subset of Gherkin the factory's steps use, and of its step patterns, a subset of
// Cucumber Expressions, read for read: the same problems, worded the same, in the same order, and the same scenarios
// (each the pickle @cucumber/gherkin compiles). It keeps which problems end the reading of a file (stop) and which do
// not (fail), so both readers give the same list. It uses node's standard library only. Everything from here to the
// end of the section is self-contained: a test of gleipnir runs this section alone against gungnir's reader.

const MAX_FEATURE_FILE_BYTES = 64 << 10; // gungnir's MaxFeatureFileBytes
const MAX_SCENARIO_PROBLEMS = 50;        // and maxErrors, the most problems a refusal lists
const MAX_LISTED_OPERATIONS = 30;        // and maxListedOperations, the most operation ids a problem lists
const GHERKIN_LANGUAGE = /^#[ \t]*language[ \t]*:[ \t]*[a-zA-Z_-]+[ \t]*$/; // @cucumber/gherkin's LANGUAGE_PATTERN
const GHERKIN_TAG = /^@[A-Za-z0-9_-]+$/;
const SCENARIO_ID_TAG = /^@S[0-9]+$/;
const SCENARIO_LEVELS = ['@api', '@browser'];
// The keyword lines outside the subset, by the start of a line with its indentation taken away, and what to say.
const GHERKIN_REFUSED = [
  ['Scenario Outline:', 'Scenario Outline is outside the subset: write one Scenario for each case'],
  ['Scenario Template:', 'Scenario Template is outside the subset: write one Scenario for each case'],
  ['Examples:', 'Examples is outside the subset: write one Scenario for each case'],
  ['Scenarios:', 'Scenarios is outside the subset: write one Scenario for each case'],
  ['Example:', 'Example is outside the subset: write Scenario:'],
  ['Rule:', 'Rule is outside the subset'],
  ['Ability:', 'Ability is outside the subset: write Feature:'],
  ['Business Need:', 'Business Need is outside the subset: write Feature:'],
  ['|', 'a data table is outside the subset: put the step\'s JSON in a doc string'],
  ['```', 'a doc string fenced with ``` is outside the subset: fence it with """'],
  ['* ', '* as a step keyword is outside the subset: use Given, When, Then, And or But'],
];
const GHERKIN_STEP_KEYWORDS = ['Given', 'When', 'Then', 'And', 'But']; // each with the one space Gherkin needs after it
const ESCAPED_DELIMITER = '\\"\\"\\"';

// The regular expressions of the parameter types, as gungnir copied them from @cucumber/cucumber-expressions 19.0.0:
// STRING_REGEXP and INTEGER_REGEXPS. JavaScript's own, with u, as the library runs them.
const STEP_STRING_REGEXP = String.raw`("([^"\\]*(\\[^\n\r  ][^"\\]*)*)"|'([^'\\]*(\\[^\n\r  ][^'\\]*)*)')`;
const STEP_INT_REGEXP = String.raw`((?:-?\d+)|(?:\d+))`;

// trimSet and trimLeftSet are Go's strings.Trim and strings.TrimLeft with a set of characters: a walk, never a pattern
// that backtracks over a long run.
function trimLeftSet(s, set) {
  let a = 0;
  while (a < s.length && set.includes(s[a])) a++;
  return s.slice(a);
}
function trimSet(s, set) {
  let b = s.length;
  while (b > 0 && set.includes(s[b - 1])) b--;
  return trimLeftSet(s.slice(0, b), set);
}

// newStepPattern is gungnir's NewStepPattern: [the pattern, ''], or [null, why it is outside the subset].
function newStepPattern(expr) {
  if (expr === '') return [null, 'the pattern is empty'];
  let src = '^';
  const kinds = [];
  for (let rest = expr; rest !== '';) {
    let i = rest.search(/[\\()/{}]/);
    if (i < 0) i = rest.length;
    src += rest.slice(0, i).replace(/[\\^$.*+?()[\]{}|/]/g, '\\$&');
    rest = rest.slice(i);
    if (rest === '') break;
    let problem = '';
    switch (rest[0]) {
      case '\\':
        problem = '\\ an escape is outside the step pattern subset';
        break;
      case '(':
      case ')':
        problem = '( ) optional text is outside the step pattern subset';
        break;
      case '/':
        problem = '/ alternation is outside the step pattern subset';
        break;
      case '}':
        problem = 'a } with no { before it';
        break;
      default: { // {
        const end = rest.indexOf('}');
        if (end < 0) {
          problem = 'a { with no } after it';
          break;
        }
        const kind = rest.slice(1, end);
        if (kind === 'string') src += STEP_STRING_REGEXP;
        else if (kind === 'int') src += STEP_INT_REGEXP;
        else problem = `the parameter type {${kind}} is outside the step pattern subset: use {string} or {int}`;
        if (!problem) kinds.push(kind);
        rest = rest.slice(end + 1);
      }
    }
    if (problem) return [null, problem];
  }
  return [{ source: expr, re: new RegExp(`${src}$`, 'u'), kinds }, ''];
}

// stepMatch is gungnir's StepPattern.Match: the arguments, in order, or null when the text does not match. A {string}
// is given without its quotes, an escaped quote of either kind unescaped, and an {int} as written.
function stepMatch(p, text) {
  const m = p.re.exec(text);
  if (m === null) return null;
  const args = [];
  let g = 1; // the group of the next parameter
  for (const kind of p.kinds) {
    if (kind === 'string') { // the parameter, its double-quoted text and repeat, its single-quoted text and repeat
      const s = m[g + 1] !== undefined ? m[g + 1] : (m[g + 3] ?? '');
      args.push(s.replace(/\\(["'])/g, '$1'));
      g += 5;
    } else {
      args.push(m[g]);
      g++;
    }
  }
  return args;
}

// parseStepPatterns is gungnir's ParseStepPatterns, of the realm's file: [the patterns, ''], or [null, the problem].
// One pattern per line, its spaces and tabs around it taken away; blank lines and lines that start with # are skipped. A
// file with no pattern is refused.
function parseStepPatterns(text) {
  const out = [];
  const lines = text.split('\n');
  for (let i = 0; i < lines.length; i++) {
    const line = trimSet(lines[i], ' \t\r');
    if (line === '' || line.startsWith('#')) continue;
    const [p, problem] = newStepPattern(line);
    if (problem) return [null, `line ${i + 1}: the step pattern ${line}: ${problem}`];
    out.push(p);
  }
  if (out.length === 0) return [null, 'the file holds no step pattern'];
  return [out, ''];
}

// The factory's generic step "I call <operation>", with a body or without: the operation is the argument.
const CALL_STEPS = [newStepPattern('I call {string}')[0], newStepPattern('I call {string} with:')[0]];

// listIDs is gungnir's: the ids, at most MAX_LISTED_OPERATIONS of them, and then how many more.
function listIDs(ids) {
  let s = ids.slice(0, MAX_LISTED_OPERATIONS).join(', ');
  if (ids.length > MAX_LISTED_OPERATIONS) s += ` and ${ids.length - MAX_LISTED_OPERATIONS} more`;
  return s;
}

// gherkinRefusedChar is the rule of gungnir's reader on a character other than a tab: a control character, a space of
// Unicode other than the space, and U+FEFF.
function gherkinRefusedChar(c) {
  return c <= 0x1f || (c >= 0x7f && c <= 0x9f) || c === 0xa0 || c === 0x1680 || (c >= 0x2000 && c <= 0x200a) ||
    c === 0x2028 || c === 0x2029 || c === 0x202f || c === 0x205f || c === 0x3000 || c === 0xfeff;
}

// GherkinStop ends the reading of a file at its first problem of structure: what follows cannot be read.
class GherkinStop extends Error {}

// readScenarios is gungnir's Scenarios.ReadAgainst: it reads files, a list of {name, text}, in order, and returns
// {scenarios, problems}: the scenarios, or null and the problems, at most MAX_SCENARIO_PROBLEMS of them. steps are the
// step patterns, which every step's text must match, and operations the binding contract's operation ids, which every
// "I call" must name; null or an empty list is not given, and its rule is skipped.
function readScenarios(files, steps, operations) {
  if (steps !== null && steps.length === 0) steps = null;
  if (operations !== null && operations.length === 0) operations = null;
  const out = [];
  const problems = [];
  const names = new Set();
  const ids = new Set();
  files.forEach((f, i) => {
    if (names.has(f.name)) problems.push(`/files/${i}/name: the file name ${f.name} is used twice: give each file its own name`);
    names.add(f.name);
    const r = readFeature(`/files/${i}/text`, f.name, f.text, steps, operations, ids);
    out.push(...r.scenarios);
    problems.push(...r.problems);
  });
  if (problems.length > 0) return { scenarios: null, problems: problems.slice(0, MAX_SCENARIO_PROBLEMS) };
  return { scenarios: out, problems: [] };
}

// readFeature is gungnir's gherkinReader of one file: its scenarios, or none when a problem of structure stopped the
// reading, and its problems. ids are the scenario ids of the files read before, and of this one.
function readFeature(at, file, text, steps, operations, ids) {
  const problems = [];
  const scenarios = [];
  const background = [];
  let openAt = 0; // the line of the scenario read last, until it is closed
  const fail = (line, why) => problems.push(`${at}: ${line > 0 ? `line ${line}: ` : ''}${why}`);
  const stop = (line, why) => {
    fail(line, why);
    throw new GherkinStop();
  };
  // A JavaScript string is always text; gungnir's reader also refuses one that is not UTF-8, which a JSON document
  // cannot hold.
  const bytes = Buffer.byteLength(text, 'utf8');
  if (bytes > MAX_FEATURE_FILE_BYTES) {
    fail(0, `the text is ${bytes} bytes; the most is ${MAX_FEATURE_FILE_BYTES}`);
    return { scenarios: [], problems };
  }
  const lines = text.split('\n');

  // matchStep refuses a step whose text matches none of the step patterns, and, given the contract's operations, a
  // step that calls an operation not among them.
  const matchStep = (n, step) => {
    if (operations !== null) {
      for (const p of CALL_STEPS) {
        const args = stepMatch(p, step);
        if (args !== null && !operations.includes(args[0])) {
          fail(n, `the step calls the operation ${args[0]}, which is not in the binding contract: call one of ${listIDs(operations)}`);
        }
      }
    }
    if (steps === null || steps.some((p) => stepMatch(p, step) !== null)) return;
    fail(n, `the step "${step}" matches no step pattern`);
  };

  // startScenario opens a scenario at line n and checks its tags: one id that no scenario read before has, and one
  // level.
  const startScenario = (n, name, tags) => {
    const sc = { file, id: '', level: '', operations: [], name, tags: [...tags], steps: [] };
    const idTags = tags.filter((t) => SCENARIO_ID_TAG.test(t));
    const levels = tags.filter((t) => !SCENARIO_ID_TAG.test(t) && SCENARIO_LEVELS.includes(t));
    if (idTags.length === 0) fail(n, 'the scenario has no id tag, such as @S01');
    else if (idTags.length === 1) {
      sc.id = idTags[0].slice(1);
      if (ids.has(sc.id)) fail(n, `the scenario id ${sc.id} is used twice: give each scenario its own id`);
      ids.add(sc.id);
    } else fail(n, `the scenario has two id tags, ${idTags[0]} and ${idTags[1]}: give it one`);
    if (levels.length === 0) fail(n, 'the scenario has no level tag: @api or @browser');
    else if (levels.length === 1) sc.level = levels[0].slice(1);
    else fail(n, `the scenario has two level tags, ${levels[0]} and ${levels[1]}: give it one`);
    scenarios.push(sc);
    openAt = n;
  };

  // endScenario closes the scenario read last: as Gherkin compiles it, its steps are the Background's, then its own,
  // and a scenario with no step of its own gets none of the Background's, so it is refused.
  const endScenario = () => {
    if (openAt === 0) return;
    const sc = scenarios[scenarios.length - 1];
    if (sc.steps.length === 0) fail(openAt, 'the scenario has no step');
    openAt = 0;
    sc.steps = [...background.map((s) => ({ ...s })), ...sc.steps];
    for (const s of sc.steps) {
      for (const p of CALL_STEPS) {
        const args = stepMatch(p, s.text);
        if (args !== null && !sc.operations.includes(args[0])) sc.operations.push(args[0]);
      }
    }
  };

  // docString reads the doc string that opens at line i and gives its content to the step read last. It returns the
  // index of the closing line.
  const docString = (i) => {
    const open = lines[i];
    const trimmed = trimLeftSet(open, ' \t');
    if (trimSet(trimmed.slice(3), ' \t') !== '') stop(i + 1, 'a doc string with a content type is outside the subset: write """ alone');
    const indent = open.length - trimmed.length;
    const content = [];
    for (let j = i + 1; j < lines.length; j++) {
      let line = lines[j];
      const lt = trimLeftSet(line, ' \t');
      if (lt.startsWith('"""')) {
        if (trimSet(lt.slice(3), ' \t') !== '') stop(j + 1, 'text after the closing """ is outside the subset');
        const list = scenarios.length > 0 ? scenarios[scenarios.length - 1].steps : background;
        list[list.length - 1].doc_string = content.join('\n');
        return j;
      }
      line = line.length - lt.length < indent ? lt : line.slice(indent);
      if (line.split(ESCAPED_DELIMITER).length > 2) {
        stop(j + 1, `the line holds the escaped delimiter ${ESCAPED_DELIMITER} twice: Gherkin unescapes only the first`);
      }
      content.push(line.replace(ESCAPED_DELIMITER, '"""'));
    }
    return stop(i + 1, 'the doc string is not closed');
  };

  // otherLine refuses a line under a Scenario or a Background that is not a step. Gherkin reads one before the first
  // step as a description, so each kind is refused by name: a step keyword in another case or followed by a tab, and a
  // description. Gherkin refuses one after a step.
  const otherLine = (n, trimmed, beforeSteps) => {
    const space = trimmed.indexOf(' ');
    const word = space < 0 ? trimmed : trimmed.slice(0, space);
    const rest = space < 0 ? '' : trimmed.slice(space + 1);
    const tab = word.indexOf('\t');
    const kw = tab < 0 ? word : word.slice(0, tab);
    for (const k of GHERKIN_STEP_KEYWORDS) {
      // Go's strings.EqualFold: no character outside ASCII folds to a letter of a step keyword.
      if (/^[\x00-\x7f]*$/.test(kw) && kw.toLowerCase() === k.toLowerCase()) {
        if (kw !== k) stop(n, `the step keyword ${kw} is outside the subset: write ${k}`);
        else if (tab >= 0) stop(n, `a tab after the step keyword ${k} is outside the subset: write one space`);
        else if (rest === '') stop(n, 'the step has no text');
      }
    }
    if (beforeSteps) stop(n, 'a description under a Scenario or a Background is outside the subset: write steps only');
    stop(n, 'the line is not a step, a tag, a comment or a keyword of the subset');
  };

  // walk reads the lines in order. state is where the reader is: before the Feature, in its description, in the
  // Background, or in a scenario.
  const walk = () => {
    const START = 0;
    const DESCRIPTION = 1;
    const BACKGROUND = 2;
    const SCENARIO = 3;
    let state = START;
    let tags = [];
    let tagsAt = 0;
    let withAt = 0; // the line of a step that ends in with:, whose doc string must come next
    for (let i = 0; i < lines.length; i++) {
      const n = i + 1;
      const trimmed = trimLeftSet(lines[i], ' \t');
      const fence = trimmed.startsWith('"""');
      if (GHERKIN_LANGUAGE.test(trimmed)) stop(n, '# language: is outside the subset: the steps are English');
      for (const [prefix, problem] of GHERKIN_REFUSED) {
        if (trimmed.startsWith(prefix)) stop(n, problem);
      }
      if (withAt > 0 && !fence) stop(withAt, 'the step ends in with: but no doc string follows it on the next line');
      if (tagsAt > 0 && !trimmed.startsWith('@') && !trimmed.startsWith('Scenario:')) {
        if (trimmed.startsWith('Feature:')) stop(n, 'tags on the Feature are outside the subset: put the tags on each Scenario');
        else if (trimmed.startsWith('Background:')) stop(n, 'tags on a Background are outside the subset: put the tags on each Scenario');
        else stop(n, 'the tags are not right above a Scenario');
      }
      const keyword = GHERKIN_STEP_KEYWORDS.find((k) => trimmed.startsWith(`${k} `));
      const step = keyword === undefined ? '' : trimSet(trimmed.slice(keyword.length + 1), ' \t');
      if (fence) {
        if (withAt === 0) stop(n, 'a doc string after a step that does not end in with: is outside the subset');
        withAt = 0;
        i = docString(i);
      } else if (trimmed === '' || trimmed.startsWith('#')) {
        // a blank line or a comment
      } else if (trimmed.startsWith('@')) {
        for (const t of trimmed.split(/[ \t]/)) {
          if (t === '') continue;
          if (!GHERKIN_TAG.test(t)) stop(n, `the tag ${t} is outside the subset: a tag is @ then letters, digits, _ and -`);
          tags.push(t);
        }
        if (tagsAt === 0) tagsAt = n;
      } else if (state === START && !trimmed.startsWith('Feature:')) {
        stop(n, 'the file must start with Feature:, after comments and blank lines');
      } else if (trimmed.startsWith('Feature:')) {
        if (state !== START) stop(n, 'a second Feature: a file holds one');
        state = DESCRIPTION;
      } else if (trimmed.startsWith('Background:')) {
        if (state === SCENARIO) stop(n, 'a Background after a Scenario: put it before the first Scenario');
        if (state === BACKGROUND) stop(n, 'a second Background: a file holds at most one');
        state = BACKGROUND;
      } else if (trimmed.startsWith('Scenario:')) {
        endScenario();
        startScenario(n, trimSet(trimmed.slice('Scenario:'.length), ' \t'), tags);
        tags = [];
        tagsAt = 0;
        state = SCENARIO;
      } else if (keyword !== undefined) {
        if (state === DESCRIPTION) stop(n, 'a step before any Background or Scenario');
        if (step === '') stop(n, 'the step has no text');
        matchStep(n, step);
        if (state === BACKGROUND) background.push({ text: step });
        else scenarios[scenarios.length - 1].steps.push({ text: step });
        if (step.endsWith('with:')) withAt = n;
      } else if (state !== DESCRIPTION) {
        otherLine(n, trimmed, state === BACKGROUND ? background.length === 0 : scenarios[scenarios.length - 1].steps.length === 0);
      }
    }
    if (withAt > 0) stop(withAt, 'the step ends in with: but no doc string follows it on the next line');
    if (tagsAt > 0) stop(tagsAt, 'the tags are not right above a Scenario');
    endScenario();
  };

  try {
    for (let i = 0; i < lines.length; i++) {
      if (lines[i].endsWith('\r')) lines[i] = lines[i].slice(0, -1);
      for (const c of lines[i]) {
        const cp = c.codePointAt(0);
        if (cp !== 0x09 && gherkinRefusedChar(cp)) {
          stop(i + 1, `the character U+${cp.toString(16).toUpperCase().padStart(4, '0')} is outside the subset: use spaces and tabs`);
        }
      }
    }
    walk();
  } catch (e) {
    if (!(e instanceof GherkinStop)) throw e;
    return { scenarios: [], problems };
  }
  if (scenarios.length === 0) fail(0, 'the file holds no Scenario');
  return { scenarios, problems };
}
// ---- end of ygg.scenarios/v1's reader ----

// The scenarios step's inputs scenario_steps and contract, where its workspace holds them (gleipnir's
// submit.ScenarioStepsFile and submit.BoundContractFile): the step patterns of the web realm, and the binding
// contract's OpenAPI text. Odin's own check of the answer, given both, is the authority; this one reads what is there.
const SCENARIO_STEPS = ['inputs', 'scenario_steps.txt'];
const BOUND_CONTRACT = ['inputs', 'contract.yaml'];
const SCENARIOS_NOTE = 'this check reads the scenarios with what the workspace holds';

// scenariosRules is gungnir's Scenarios.ReadAgainst, given the lists the workspace holds: the step patterns and the
// binding contract's operation ids. A file that is not there skips its rule, and ctx.note names it. A blocked answer is
// not read.
function scenariosRules(d, ctx) {
  if (d.blocked !== undefined) return [];
  const notes = [];
  let steps = null;
  const stepsText = workspaceInput(SCENARIO_STEPS);
  if (stepsText === null) notes.push(`it found no ${SCENARIO_STEPS.join('/')}, so it did not match each step to a step pattern`);
  else {
    const [patterns, problem] = parseStepPatterns(stepsText);
    if (problem) throw new Refusal(inputRefusal(SCENARIO_STEPS, problem));
    steps = patterns;
  }
  let operations = null;
  const contractText = workspaceInput(BOUND_CONTRACT);
  if (contractText === null) notes.push(`it found no ${BOUND_CONTRACT.join('/')}, so it did not check the operation each "I call" names`);
  else {
    const problems = [];
    operations = readContract(contractText, (at, why) => problems.push(`${at}: ${why}`));
    if (problems.length > 0) throw new Refusal(inputRefusal(BOUND_CONTRACT, sortedDistinct(problems).join('; ')));
  }
  if (notes.length > 0) ctx.note = `${SCENARIOS_NOTE}: ${notes.join('; ')}`;
  // As Go's JSON decoder reads half a surrogate pair.
  const files = d.files.map((f) => ({ name: f.name.replace(HALF_PAIR, '\uFFFD'), text: f.text.replace(HALF_PAIR, '\uFFFD') }));
  return readScenarios(files, steps, operations).problems;
}

// inputRefusal says that a file of the step's inputs is there and does not hold: the check cannot be what Odin's is.
function inputRefusal(segs, problem) {
  const file = segs.join('/');
  return `the scenarios can't be checked: ${file}, a file of the step's inputs, does not hold. ${file}: ${problem}`;
}

// workspaceInput reads a file of the step's inputs in the session's working directory, as readDraft reads a draft: its
// text, or null when it is not there. One that is there and can't be read (through a link, not a regular file, not
// UTF-8) is refused, never skipped.
function workspaceInput(segs) {
  const file = segs.join('/');
  try {
    fs.lstatSync(path.join(process.cwd(), ...segs));
  } catch (e) {
    if (e.code === 'ENOENT' || e.code === 'ENOTDIR') return null;
    throw new Refusal(`${file} can't be read: ${e.code ?? e.message}`);
  }
  try {
    return new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(readRegular(segs, file));
  } catch (e) {
    if (e instanceof Refusal) throw e;
    throw new Refusal(`${file} is not UTF-8 text`);
  }
}

// ---- ygg.proposal/v1 and ygg.delta/v1: gungnir's rules of the change graph (schema/proposal.go, schema/delta.go) ----
const CONTRACT_PROPOSAL = 'ygg.proposal/v1';
const CONTRACT_DELTA = 'ygg.delta/v1';

// leafRules is gungnir's uniqueLeaves: a leaf given twice.
function leafRules(leaves, errors) {
  const seen = new Set();
  (leaves ?? []).forEach((l, i) => {
    if (seen.has(l)) errors.push(`/leaves/${i}: the leaf ${l} is used twice`);
    seen.add(l);
  });
}

// proposalRules is Proposal.Check: an open question id given twice, a leaf given twice.
function proposalRules(d) {
  const errors = dupIds(d.open_questions, '/open_questions', 'the open question id');
  leafRules(d.leaves, errors);
  return errors;
}

// deltaRules is Delta.Check: a requirement id given twice, a leaf given twice, a leaf that is not a clean relative path
// (not absolute, not "." or "..", with no ".." segment).
function deltaRules(d) {
  const errors = dupIds(d.requirements, '/requirements', 'the requirement id');
  leafRules(d.leaves, errors);
  (d.leaves ?? []).forEach((l, i) => {
    if (l.startsWith('/') || l === '.' || l === '..' || l.startsWith('../') || l.includes('/../') || l.endsWith('/..')) {
      errors.push(`/leaves/${i}: the leaf ${l} must be a relative path with no "..", and not "."`);
    }
  });
  return errors;
}
// ---- end of the change graph's rules ----

const RULES = {
  [CONTRACT_API]: contractRules,
  [CONTRACT_SCENARIOS]: scenariosRules,
  [CONTRACT_PROPOSAL]: proposalRules,
  [CONTRACT_DELTA]: deltaRules,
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
  if (contract === CONTRACT_API || contract === CONTRACT_SCENARIOS) yamlLib ??= (await import(pathToFileURL(path.join(here, '..', 'lib', 'ygg-submit', 'node_modules', 'yaml', 'dist', 'index.js')).href)).default;
  let errors;
  let note = ''; // what the rules did not read: of a prototype or a shell, or the scenarios' lists the workspace lacks
  let ordered = false;
  if (validate(doc)) {
    // What a rule reads beside the document, and what it read: the design input, once, and whether it read markup.
    let design;
    const ctx = { markup: false, unjoined: false, design: () => (design ??= designInput()), note: '' };
    errors = (RULES[contract]?.(doc, ctx)) ?? [];
    note = markupNote(ctx) || ctx.note;
    // The scenarios' problems are listed in the order the reader meets them, as gungnir lists them: not sorted.
    ordered = contract === CONTRACT_SCENARIOS;
  } else errors = (validate.errors ?? []).filter((e) => e.keyword !== 'if').map(sentence);
  if (errors.length === 0) return { text: `accepted: the document is a valid ${contract}${note ? ` (${note})` : ''}` };
  errors = ordered ? errors.slice(0, MAX_ERRORS) : sortedDistinct(errors);
  if (note) errors.push(`(document): ${note}`);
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
function readDraft(file) { return readDraftBytes(file).toString('utf8'); }

// openAPIDraft is the document of an openapi_file: {"openapi": the file's text}, its bytes as they are (a byte-order
// mark kept), which must be UTF-8, as Odin's adapters read it (gleipnir submit.Document).
function openAPIDraft(file) {
  const contract = process.env.YGG_OUTPUT_CONTRACT ?? '';
  if (contract !== CONTRACT_API) throw new Refusal(`openapi_file is for ${CONTRACT_API}; this session returns ${contract || '(unset)'}`);
  let text;
  try {
    text = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(readDraftBytes(file));
  } catch (e) {
    if (e instanceof Refusal) throw e;
    throw new Refusal(`${file} is not UTF-8 text`);
  }
  return { openapi: text };
}

// readDraftBytes is readDraft's bytes.
function readDraftBytes(file) {
  if (typeof file !== 'string' || file === '') throw new Refusal('file must be the path of a draft under out/');
  if (file.endsWith('/')) throw new Refusal('file must name a file');
  return readRegular(draftSegments('file', file, 'a draft'), file);
}

// draftSegments are the segments of a draft's path p, given as the argument arg: relative to the working directory, no
// .. segment, and under out/.
function draftSegments(arg, p, what) {
  if (p.includes('\0') || path.isAbsolute(p)) throw new Refusal(`${arg} must be relative to the working directory`);
  const segs = p.split('/').filter((s) => s !== '' && s !== '.');
  if (segs.includes('..')) throw new Refusal(`${arg} may not hold a .. segment`);
  if (segs.length < 2 || segs[0] !== 'out') throw new Refusal(`${arg} must be ${what} under out/`);
  return segs;
}

// featuresDraft is the document of a features_dir (ygg.scenarios/v1): {"files": [...]}, each regular .feature file of
// the folder, in the order of the bytes of their names, named by its file name, its text its bytes as they are (a
// byte-order mark kept), which must be UTF-8, as Odin's adapters read it (gleipnir submit.Document). The folder is
// under out/, reached through no symbolic link, and holds those files alone: every other entry is refused by name,
// never skipped, and so is a folder with no file.
const FEATURE = '.feature';

function featuresDraft(dir) {
  const contract = process.env.YGG_OUTPUT_CONTRACT ?? '';
  if (contract !== CONTRACT_SCENARIOS) throw new Refusal(`features_dir is for ${CONTRACT_SCENARIOS}; this session returns ${contract || '(unset)'}`);
  if (typeof dir !== 'string' || dir === '') throw new Refusal('features_dir must be the path of a folder under out/');
  const segs = draftSegments('features_dir', dir, 'a folder');
  const shown = segs.join('/');
  let p = process.cwd();
  // The last segment is told by its place, not its name: out/a/a names the folder a in the folder a.
  for (const [i, seg] of segs.entries()) {
    p = path.join(p, seg);
    let st;
    try { st = fs.lstatSync(p); } catch { throw new Refusal(`${shown} does not exist`); }
    if (st.isSymbolicLink()) throw new Refusal(`${shown} goes through a symbolic link, which is refused`);
    if (i === segs.length - 1 && !st.isDirectory()) throw new Refusal(`${shown} is not a folder`);
  }
  const names = fs.readdirSync(p).sort((a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)));
  if (names.length === 0) throw new Refusal(`${shown} holds no .feature file: write each feature file in it`);
  const wrong = [];
  let bytes = 0;
  for (const name of names) {
    let st;
    try { st = fs.lstatSync(path.join(p, name)); } catch { throw new Refusal(`${shown}/${name} can't be read`); }
    if (st.isSymbolicLink()) wrong.push(`${shown}/${name} is a symbolic link`);
    else if (st.isDirectory()) wrong.push(`${shown}/${name} is a folder`);
    else if (!name.endsWith(FEATURE)) {
      wrong.push(name.toLowerCase().endsWith(FEATURE) ? `${shown}/${name} does not end in ${FEATURE}, in lower case` : `${shown}/${name} is not a ${FEATURE} file`);
    } else if (!st.isFile()) wrong.push(`${shown}/${name} is not a regular file`);
    else bytes += st.size;
  }
  if (wrong.length > 0) {
    throw new Refusal(`${shown} must hold its regular ${FEATURE} files and nothing else; take these out of it:\n${wrong.join('\n')}`);
  }
  if (bytes > MAX_FILE) throw new Refusal(`the ${FEATURE} files of ${shown} are ${bytes} bytes in all, over the limit of ${MAX_FILE}`);
  return {
    files: names.map((name) => {
      const file = `${shown}/${name}`;
      try {
        return { name, text: new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(readRegular([...segs, name], file)) };
      } catch (e) {
        if (e instanceof Refusal) throw e;
        throw new Refusal(`${file} is not UTF-8 text`);
      }
    }),
  };
}

// readDesign reads a file of the design input's copy in the session's working directory, as readDraft reads a draft, or
// returns null for one that is not there or that it may not read: a session with no design input has none.
function readDesign(segs) {
  try {
    return readRegular(segs, segs.join('/')).toString('utf8');
  } catch (e) {
    if (e instanceof Refusal) return null;
    throw e;
  }
}

// readRegular reads the bytes of the file at segs, the segments of a path under the working directory that file names: no
// symlink on any segment, a regular file of at most 4 MiB, inside the folder of the first segment.
function readRegular(segs, file) {
  let p = process.cwd();
  // The last segment is told by its place, not its name: out/a.json/a.json names the file a.json in the folder a.json.
  for (const [i, seg] of segs.entries()) {
    p = path.join(p, seg);
    let st;
    try { st = fs.lstatSync(p); } catch { throw new Refusal(`${file} does not exist`); }
    if (st.isSymbolicLink()) throw new Refusal(`${file} goes through a symbolic link, which is refused`);
    if (i === segs.length - 1 && !st.isFile()) throw new Refusal(`${file} is not a regular file`);
  }
  let fd;
  try {
    // O_NONBLOCK: a FIFO swapped in after the lstat must not stop the server.
    fd = fs.openSync(p, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
    // The opened file must sit under the real folder: a directory swapped for a link after the lstat is caught here.
    const opened = fs.readlinkSync(`/proc/self/fd/${fd}`);
    if (!opened.startsWith(path.join(fs.realpathSync(process.cwd()), segs[0]) + path.sep)) throw new Refusal(`${file} is not under ${segs[0]}/`);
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
    return buf.subarray(0, n);
  } catch (e) {
    if (e instanceof Refusal) throw e;
    throw new Refusal(`${file} can't be read: ${e.code ?? e.message}`);
  } finally {
    if (fd !== undefined) fs.closeSync(fd);
  }
}

async function callTool(name, args) {
  const contract = process.env.YGG_OUTPUT_CONTRACT ?? '';
  const keys = [...(name === 'submit' ? ['output'] : []), 'file', ...Object.keys(DRAFT_FORMS)];
  const extra = Object.keys(args).filter((k) => !keys.includes(k));
  if (extra.length) throw new Refusal(`unknown argument ${extra.join(', ')}`);
  if (keys.filter((k) => k in args).length !== 1) {
    const shown = keys.filter((k) => DRAFT_FORMS[k]?.contract === undefined || DRAFT_FORMS[k].contract === contract);
    throw new Refusal(shown.length === 1 ? `${name} takes ${shown[0]}` : `${name} takes one of ${shown.slice(0, -1).join(', ')} and ${shown.at(-1)}`);
  }
  let doc;
  if ('file' in args) doc = parseDocument(readDraft(args.file));
  else if ('openapi_file' in args) doc = openAPIDraft(args.openapi_file);
  else if ('features_dir' in args) doc = featuresDraft(args.features_dir);
  else {
    doc = args.output;
    // A model may pass the object as a JSON string (the probe saw Claude Code do it): exactly one JSON object.
    if (typeof doc === 'string') doc = parseOutputString(doc);
    if (doc === null || typeof doc !== 'object' || Array.isArray(doc)) throw new Refusal('output must be a JSON object');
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
      return reply(id, { result: { tools: toolsFor(process.env.YGG_OUTPUT_CONTRACT ?? '') } });
    case 'tools/call': {
      const p = req.params;
      const tool = p && toolsFor('').find((t) => t.name === p.name);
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
// A request ends at \n alone: readline also ends a line at U+2028 and U+2029, which a JSON string may hold as they are.
const take = (line) => {
  line = line.replace(/\r$/, '');
  if (line.trim() === '') return;
  queue = queue.then(() => handle(line)).catch((e) => {
    process.stderr.write(`ygg-submit: ${e.stack ?? e}\n`);
    broken(line, e);
  });
};
let pending = '';
process.stdin.setEncoding('utf8');
process.stdin.on('data', (chunk) => { // a chunk is split alone, so a long request is not read again at each chunk
  const lines = chunk.split('\n');
  if (lines.length === 1) {
    pending += chunk;
    return;
  }
  take(pending + lines[0]);
  lines.slice(1, -1).forEach(take);
  pending = lines.at(-1);
});
process.stdin.on('end', () => take(pending));
