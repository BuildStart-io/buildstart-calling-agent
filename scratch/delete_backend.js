const { Client } = require('ssh2');
const conn = new Client();
conn.on('ready', () => {
  const commands = `
    curl -s -X DELETE http://127.0.0.1:8080/api/sessions/4ae3db431ad8e844af8e95d33513cc71 &&
    curl -s -X DELETE http://127.0.0.1:8080/api/sessions/153b9a4aa75966aae62c982508a966ef &&
    curl -s http://127.0.0.1:8080/api/sessions
  `;
  conn.exec(commands, (err, stream) => {
    if (err) throw err;
    let out = '';
    stream.on('close', () => { console.log(out); conn.end(); });
    stream.on('data', (d) => { out += d.toString(); });
    stream.stderr.on('data', (d) => { out += 'STDERR: ' + d.toString(); });
  });
}).on('error', (err) => {
  console.error("SSH ERROR:", err.message);
}).connect({ host: '178.104.127.220', port: 22, username: 'root', password: 'JXRMVeRM7Wcq', readyTimeout: 10000 });
