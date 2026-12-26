// The stand-in provider of integration_test.go: TLS under the provider's name with the test's own certificate, on the
// port of STANDIN_PORT, with made-up answers that drive each session through its steps. A session is named in its
// prompt: "[session <name>]". For each request it says whether the credential was the made-up one, of which it knows
// the SHA-256 alone, and whether a placeholder reached it. For a request with pictures it says the SHA-256 of each
// picture's bytes. Standard library only.
'use strict';
const https = require('https'), fs = require('fs'), crypto = require('crypto');
const W = '/tmp/w/';
const T = (name, input) => ({ tool: name, input });
const add = T('Read', { file_path: W + 'add.js' });
const thinking = { type: 'thinking', thinking: 'made up', signature: 'bWFkZXVw' };
const pair = [add, 'ok'];
const STEPS = {
  task: [add, T('Edit', { file_path: W + 'add.js', old_string: 'a - b', new_string: 'a + b' }), T('Bash', { command: 'node test.js', description: 'Run the test' }), 'done'],
  reviewer: [add, T('Grep', { pattern: 'add', path: W }), T('mcp__ygg__submit', { output: { findings: [] } }), 'done'],
  thinking: [{ blocks: [thinking, add] }, { blocks: [thinking, { type: 'text', text: 'ok' }] }],
  compact: [T('Read', { file_path: W + 'part.txt' }), T('Read', { file_path: W + 'last.txt' }), 'pear'],
  'pair-a': pair, 'pair-b': pair,
};
const at = {}, waiting = [];
let n = 0;
https.createServer({ key: fs.readFileSync('/key.pem'), cert: fs.readFileSync('/cert.pem') }, (req, res) => {
  const chunks = [];
  req.on('data', (c) => chunks.push(c));
  req.on('end', () => {
    const raw = Buffer.concat(chunks).toString(), auth = req.headers.authorization || '';
    const good = crypto.createHash('sha256').update(auth.replace(/^Bearer /, '')).digest('hex') === process.env.MADE_UP_SHA256;
    const name = (raw.match(/\[session ([a-z-]+)\]/) || [])[1] || 'none';
    console.log(JSON.stringify({ session: name, n: ++n, made_up_credential: good, placeholder_seen: /made-up-placeholder/.test(JSON.stringify(req.headers) + raw), path: req.url.split('?')[0] }));
    const json = (status, body) => { res.writeHead(status, { 'content-type': 'application/json' }); res.end(JSON.stringify(body)); };
    if (!good) return json(401, { type: 'error', error: { type: 'authentication_error', message: 'made up' } });
    let j;
    try { j = JSON.parse(raw); } catch { return json(400, { type: 'error', error: { type: 'invalid_request_error', message: 'made up' } }); }
    const pictures = (j.messages || []).flatMap((m) => (Array.isArray(m.content) ? m.content : []))
      .filter((b) => b.type === 'image' && b.source).map((b) => crypto.createHash('sha256').update(Buffer.from(b.source.data || '', 'base64')).digest('hex'));
    if (pictures.length) console.log(JSON.stringify({ session: name, pictures }));
    if (req.url.includes('/count_tokens')) return json(200, { input_tokens: Math.round(raw.length / 4) });
    const summary = /provide your summary/i.test(JSON.stringify((j.messages || []).slice(-2))); // the request to compact
    let step;
    if (summary) step = `<summary>A made-up summary [session ${name}]. The next step is to read last.txt.</summary>`;
    else {
      const s = STEPS[name] || ['ok'], i = (at[name] = (at[name] ?? -1) + 1);
      step = s[Math.min(i, s.length - 1)];
    }
    const blocks = (step.blocks || [step]).map((b, i) => (typeof b === 'string' ? { type: 'text', text: b } : b.tool ? { type: 'tool_use', id: `toolu_${n}_${i}`, name: b.tool, input: b.input } : b));
    const stop_reason = blocks.some((b) => b.type === 'tool_use') ? 'tool_use' : 'end_turn';
    const usage = { input_tokens: Math.round(raw.length / 4), output_tokens: 13, cache_creation_input_tokens: 0, cache_read_input_tokens: 3 };
    const message = { id: 'msg_' + n, type: 'message', role: 'assistant', model: j.model, content: [], stop_reason: null, stop_sequence: null, usage };
    const answer = () => {
      if (!j.stream) return json(200, { ...message, content: blocks, stop_reason });
      const events = [['message_start', { message }]];
      blocks.forEach((b, index) => {
        const [start, deltas] = b.type === 'thinking' ? [{ type: 'thinking', thinking: '', signature: '' }, [{ type: 'thinking_delta', thinking: b.thinking }, { type: 'signature_delta', signature: b.signature }]]
          : b.type === 'tool_use' ? [{ ...b, input: {} }, [{ type: 'input_json_delta', partial_json: JSON.stringify(b.input) }]]
            : [{ type: 'text', text: '' }, [{ type: 'text_delta', text: b.text }]];
        events.push(['content_block_start', { index, content_block: start }], ...deltas.map((delta) => ['content_block_delta', { index, delta }]), ['content_block_stop', { index }]);
      });
      events.push(['message_delta', { delta: { stop_reason, stop_sequence: null }, usage: { output_tokens: 13 } }], ['message_stop', {}]);
      res.writeHead(200, { 'content-type': 'text/event-stream' });
      res.end(events.map(([t, d]) => `event: ${t}\ndata: ${JSON.stringify({ type: t, ...d })}\n\n`).join(''));
    };
    // The first request of each of the pair is held until the other's is there too.
    if (!name.startsWith('pair-') || at[name] > 0) return answer();
    waiting.push(answer);
    if (waiting.length === 2) waiting.splice(0).forEach((f) => f());
  });
}).listen(Number(process.env.STANDIN_PORT), () => console.log(JSON.stringify({ event: 'standin-ready' })));
