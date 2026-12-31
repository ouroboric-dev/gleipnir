// The stand-in endpoint of integration_programs_test.go, on the loopback of a container with no network: the OpenAI
// protocol, with made-up answers. A session is told by its placeholder, and each of its requests is one line of
// /tmp/requests/<placeholder>. The answers lead it through four requests: it reads a file three times, then it says ok.
// The first two answers hold reasoning, one with a signature and one encrypted, in OpenRouter's form. Standard library
// only.
'use strict';
const http = require('http'), fs = require('fs');
const reasoning = [
  { type: 'reasoning.text', text: 'made up', signature: 'bWFkZSB1cCBzaWduYXR1cmU=', format: 'anthropic-claude-v1', index: 0 },
  { type: 'reasoning.encrypted', data: 'bWFkZSB1cCBkYXRh', id: 'rs_made_up', format: 'openai-responses-v1', index: 0 },
];
const at = {};
fs.mkdirSync('/tmp/requests', { recursive: true });
fs.mkdirSync('/tmp/w', { recursive: true });
fs.writeFileSync('/tmp/w/a.txt', 'made up\n');
http.createServer((req, res) => {
  const chunks = [];
  req.on('data', (c) => chunks.push(c));
  req.on('end', () => {
    const session = (req.headers.authorization || '').replace(/^Bearer /, '').replace(/[^a-z0-9-]/g, '') || 'none';
    const body = JSON.parse(Buffer.concat(chunks).toString() || '{}');
    fs.appendFileSync('/tmp/requests/' + session, JSON.stringify({ path: req.url, body }) + '\n');
    const read = (body.tools || []).map((t) => t.function).find((f) => f.name === 'read');
    // A small request of the program, such as the one for a title, has no tools. It takes no step of the session.
    const n = read ? at[session] = (at[session] ?? -1) + 1 : 'small';
    const delta = { role: 'assistant' };
    let finish = 'stop';
    if (read && n < 3) {
      const key = read.parameters.properties.filePath ? 'filePath' : 'path'; // opencode's name for it, and pi's
      if (reasoning[n]) delta.reasoning_details = [reasoning[n]];
      delta.tool_calls = [{ index: 0, id: 'call_' + n, type: 'function', function: { name: 'read', arguments: JSON.stringify({ [key]: '/tmp/w/a.txt' }) } }];
      finish = 'tool_calls';
    } else delta.content = 'ok';
    const chunk = (d, f, more) => 'data: ' + JSON.stringify({ id: 'made-up-' + n, object: 'chat.completion.chunk', created: 1, model: body.model, choices: [{ index: 0, delta: d, finish_reason: f }], ...more }) + '\n\n';
    res.writeHead(200, { 'content-type': 'text/event-stream' });
    res.end(chunk(delta, null) + chunk({}, finish, { usage: { prompt_tokens: 7, completion_tokens: 5, total_tokens: 12 } }) + 'data: [DONE]\n\n');
  });
}).listen(8080, '127.0.0.1', () => console.log('ready'));
