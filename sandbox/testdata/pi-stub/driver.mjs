// Drives the pi bridge the way pi does, with a stub of pi's ExtensionAPI (spec 3.6): it loads the bridge's default export,
// awaits the factory's promise as pi 1.10.0 documents it does, then runs the steps of a scenario and prints one JSON line.
//   node driver.mjs BRIDGE_FILE SCENARIO_JSON
// A step is {op: "call", tool, args}, {op: "kill-child", pidfile}, {op: "shutdown"}, {op: "alive", pidfile} or {op: "wait", ms}.
// The factory is not awaited by the stub when the scenario says "no-await": the test that proves the stub's await matters.
import { pathToFileURL } from 'node:url';
import { copyFileSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const [bridge, scenarioText] = process.argv.slice(2);
const scenario = JSON.parse(scenarioText);
const keepAlive = setInterval(() => {}, 1000); // the bridge may unref its child: the driver must not end while it waits

const log = [];
const tools = new Map();
const handlers = new Map();
const pi = {
  registerTool(def) { log.push('registerTool ' + def.name); tools.set(def.name, def); },
  on(event, handler) { log.push('on ' + event); (handlers.get(event) ?? handlers.set(event, []).get(event)).push(handler); },
};

// pi loads the bridge through its own loader (jiti), which reads ES module syntax whatever the file's name. Node
// itself reads a .js file with `import` as CommonJS unless it detects the syntax (22.7 and later; the CI's Node 18 does
// not), so the stub imports a copy under the .mjs name, as ygg-submit is installed under its .mjs name.
const copyDir = mkdtempSync(join(tmpdir(), 'pi-bridge-'));
const copy = join(copyDir, 'pi-bridge.mjs');
copyFileSync(bridge, copy);
process.on('exit', () => rmSync(copyDir, { recursive: true, force: true }));
const mod = await import(pathToFileURL(copy).href);
const out = { exports: typeof mod.default };
const returned = mod.default(pi);
out.factoryReturnedPromise = returned instanceof Promise;
out.toolsRightAfterFactoryReturned = [...tools.keys()];
if (!scenario.noAwait) await returned;
out.toolsAfterAwait = [...tools.keys()];
out.log = log;
out.tools = [...tools.values()].map((t) => ({ name: t.name, description: t.description, parameters: t.parameters, label: t.label }));
out.steps = [];

function alive(pid) { try { process.kill(pid, 0); return true; } catch { return false; } }
const pidOf = (file) => Number(readFileSync(file, 'utf8').trim());

for (const step of scenario.steps ?? []) {
  switch (step.op) {
    case 'call': {
      const tool = tools.get(step.tool);
      let r;
      try { r = await tool.execute('call-' + out.steps.length, step.args ?? {}, undefined, undefined, {}); } catch (e) { r = { thrown: String(e?.message ?? e) }; }
      out.steps.push(r);
      break;
    }
    case 'kill-child': process.kill(pidOf(step.pidfile), 'SIGKILL'); await new Promise((r) => setTimeout(r, step.ms ?? 300)); out.steps.push(null); break;
    case 'wait': await new Promise((r) => setTimeout(r, step.ms)); out.steps.push(null); break;
    case 'alive': out.steps.push(alive(pidOf(step.pidfile))); break;
    case 'shutdown':
      for (const h of handlers.get('session_shutdown') ?? []) await h({ reason: 'quit' }, {});
      await new Promise((r) => setTimeout(r, step.ms ?? 300));
      out.steps.push(null);
      break;
    default: throw new Error('unknown step ' + step.op);
  }
}
process.stdout.write(JSON.stringify(out) + '\n');
clearInterval(keepAlive);
process.exit(0);
