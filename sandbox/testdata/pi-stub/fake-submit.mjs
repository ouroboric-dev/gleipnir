// fake-submit: a stand-in for ygg-submit that answers every tools/call with the text in YGG_FAKE_SUBMIT_TEXT and no
// isError, so a test decides what the bridge sees. One JSON-RPC message per line over stdio, as the real server does.
import readline from 'node:readline';

const reply = (id, result) => process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id, result }) + '\n');

readline.createInterface({ input: process.stdin }).on('line', (line) => {
  let msg;
  try { msg = JSON.parse(line); } catch { return; }
  if (!msg || msg.id === undefined) return; // a notification
  switch (msg.method) {
    case 'initialize':
      reply(msg.id, { protocolVersion: '2025-06-18', capabilities: { tools: {} }, serverInfo: { name: 'fake-submit', version: '0' } });
      break;
    case 'tools/list':
      reply(msg.id, { tools: [{ name: 'submit', description: 'submit', inputSchema: { type: 'object' } }] });
      break;
    case 'tools/call':
      reply(msg.id, { content: [{ type: 'text', text: process.env.YGG_FAKE_SUBMIT_TEXT ?? '' }] });
      break;
  }
});
