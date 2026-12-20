// pi-bridge: the pi extension through which a pi session reaches ygg-submit (pi adapter, spec section 3.6). pi has no MCP
// client, so this module is one: it starts ygg-submit as a child (the session's environment, which holds
// YGG_OUTPUT_CONTRACT, is the child's), completes the MCP handshake over the child's stdio (one JSON-RPC message a line),
// asks for tools/list and registers each tool with pi as ygg_<name>, with the server's description and its inputSchema as
// the parameter schema (pi validates a JSON Schema as it is). A call is forwarded as tools/call; the answer's text is the
// tool's content and isError is kept. An accepted submit also ends the session (terminate: true), by the rule of
// gleipnir/submit.Tracker. Node's standard library only; pi loads it through jiti, a test loads it under node.
//
// The factory is async because the tools' schemas come from the child and the tools must be registered before pi fixes
// its tool set; pi awaits the factory's promise (docs/extensions.md, "Async factory functions"). The child is killed on
// session_shutdown and when this process exits; a child that is gone makes every later call return an error result.
import { spawn } from 'node:child_process';

const SUBMIT_BIN = process.env.YGG_PI_SUBMIT_BIN || '/opt/ygg/bin/ygg-submit';
const PROTOCOL = '2025-06-18';
const HANDSHAKE_MS = 30000;

// accepted is ygg-submit's answer for a valid output (submit.go, accepted).
const accepted = (contract) => `accepted: the document is a valid ${contract}`;

// isAcceptance is submit.Tracker's rule: the acceptance of the contract, exactly, or it and " (note)" on one line.
function isAcceptance(text, contract) {
  text = text.trim();
  const want = accepted(contract);
  if (text === want) return true;
  if (!text.startsWith(want + ' (') || !text.endsWith(')')) return false;
  return !text.slice(want.length + 2, -1).includes('\n');
}

// A small JSON-RPC client over the child's stdio.
class Server {
  constructor() {
    this.nextId = 1;
    this.pending = new Map();
    this.gone = null; // why the child is no longer there
    this.buffer = '';
    this.child = spawn(SUBMIT_BIN, [], { stdio: ['pipe', 'pipe', 'ignore'], env: process.env });
    this.child.on('error', (e) => this.end(`could not start ${SUBMIT_BIN}: ${e.message}`));
    this.child.on('exit', (code, signal) => this.end(`ygg-submit ended (${signal ?? `exit ${code}`})`));
    this.child.stdin.on('error', () => {}); // a closed pipe is the exit event's news
    this.child.stdout.setEncoding('utf8');
    this.child.stdout.on('data', (chunk) => this.read(chunk));
    this.child.stdout.on('close', () => this.end('ygg-submit closed its output'));
  }

  read(chunk) {
    this.buffer += chunk;
    let i;
    while ((i = this.buffer.indexOf('\n')) >= 0) { // a message ends at \n alone, as the server's does
      const line = this.buffer.slice(0, i).replace(/\r$/, '');
      this.buffer = this.buffer.slice(i + 1);
      if (line.trim() === '') continue;
      let msg;
      try { msg = JSON.parse(line); } catch { continue; }
      const p = this.pending.get(msg.id);
      if (!p) continue;
      this.pending.delete(msg.id);
      clearTimeout(p.timer);
      if (msg.error) p.reject(new Error(msg.error.message ?? JSON.stringify(msg.error)));
      else p.resolve(msg.result);
    }
  }

  end(why) {
    if (this.gone) return;
    this.gone = why;
    for (const p of this.pending.values()) { clearTimeout(p.timer); p.reject(new Error(why)); }
    this.pending.clear();
  }

  send(msg) { this.child.stdin.write(JSON.stringify({ jsonrpc: '2.0', ...msg }) + '\n'); }

  request(method, params, ms) {
    if (this.gone) return Promise.reject(new Error(this.gone));
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      const timer = ms ? setTimeout(() => { this.pending.delete(id); reject(new Error(`ygg-submit did not answer ${method} in ${ms} ms`)); }, ms) : null;
      this.pending.set(id, { resolve, reject, timer });
      this.send({ id, method, params });
    });
  }

  kill() {
    this.end('ygg-submit was stopped');
    try { this.child.kill('SIGKILL'); } catch { /* already gone */ }
  }
}

// The child and its pipes are NOT unref'd: pi 1.10.0 ends the process as soon as its own handles are done, and an unref'd
// pipe let it end with a tools/call still waiting for its answer (found with the real pi). The kill handlers end the child.
const errorResult = (text) => ({ content: [{ type: 'text', text }], details: {}, isError: true });

export default async function (pi) {
  const contract = process.env.YGG_OUTPUT_CONTRACT ?? '';
  const server = new Server();
  const stop = () => server.kill();
  process.on('exit', stop);
  pi.on('session_shutdown', stop);
  let tools;
  try {
    await server.request('initialize', { protocolVersion: PROTOCOL, capabilities: {}, clientInfo: { name: 'ygg-pi-bridge', version: '1.0.0' } }, HANDSHAKE_MS);
    server.send({ method: 'notifications/initialized' });
    tools = (await server.request('tools/list', {}, HANDSHAKE_MS)).tools ?? [];
  } catch (e) {
    server.kill();
    throw new Error(`the pi bridge could not reach ygg-submit: ${e.message}`);
  }
  for (const tool of tools) {
    pi.registerTool({
      name: `ygg_${tool.name}`,
      label: `ygg ${tool.name}`,
      description: tool.description ?? '',
      parameters: tool.inputSchema,
      async execute(_id, params) {
        if (server.gone) return errorResult(`ygg-submit is not running (${server.gone}): ${tool.name} cannot be used`);
        let result;
        try {
          result = await server.request('tools/call', { name: tool.name, arguments: params ?? {} });
        } catch (e) {
          return errorResult(`ygg-submit failed: ${e.message}`);
        }
        const text = (result?.content ?? []).filter((c) => c.type === 'text').map((c) => c.text).join('');
        const isError = result?.isError === true;
        const out = { content: [{ type: 'text', text }], details: {} };
        if (isError) out.isError = true;
        if (tool.name === 'submit' && !isError && isAcceptance(text, contract)) out.terminate = true;
        return out;
      },
    });
  }
}
