// The stand-in endpoint of integration_search_test.go, on the loopback of a container with no network: the OpenAI
// protocol, with made-up answers. They lead a session through three requests: it finds a file by name, it finds a word
// in a file, and it says ok. The words of its tools' results go to /tmp/results/<model>. Standard library only.
'use strict';
const http = require('http'), fs = require('fs');
fs.mkdirSync('/tmp/results');
fs.mkdirSync('/tmp/w/deep/down', { recursive: true });
fs.writeFileSync('/tmp/w/deep/down/one.lost', 'nothing\n');
fs.writeFileSync('/tmp/w/deep/two.txt', 'first\nthe marmalade is here\n');
http.createServer((req, res) => {
  const chunks = [];
  req.on('data', (c) => chunks.push(c));
  req.on('end', () => {
    const body = JSON.parse(Buffer.concat(chunks).toString() || '{}');
    const names = (body.tools || []).map((t) => t.function.name);
    const results = (body.messages || []).filter((m) => m.role === 'tool').map((m) => typeof m.content === 'string' ? m.content : m.content.map((p) => p.text).join(''));
    const calls = [
      { name: names.includes('glob') ? 'glob' : 'find', arguments: JSON.stringify({ pattern: '*.lost' }) }, // opencode's name for it, and pi's
      { name: 'grep', arguments: JSON.stringify({ pattern: 'marmalade' }) },
    ];
    const delta = { role: 'assistant' };
    let finish = 'stop';
    // A small request of the program, such as the one for a title, has no tools.
    if (names.length && results.length < calls.length) {
      delta.tool_calls = [{ index: 0, id: 'call_' + results.length, type: 'function', function: calls[results.length] }];
      finish = 'tool_calls';
    } else {
      delta.content = 'ok';
      if (names.length) fs.writeFileSync('/tmp/results/' + body.model, JSON.stringify(results));
    }
    const chunk = (d, f, more) => 'data: ' + JSON.stringify({ id: 'made-up', object: 'chat.completion.chunk', created: 1, model: body.model, choices: [{ index: 0, delta: d, finish_reason: f }], ...more }) + '\n\n';
    res.writeHead(200, { 'content-type': 'text/event-stream' });
    res.end(chunk(delta, null) + chunk({}, finish, { usage: { prompt_tokens: 7, completion_tokens: 5, total_tokens: 12 } }) + 'data: [DONE]\n\n');
  });
}).listen(8080, '127.0.0.1', () => console.log('ready'));
