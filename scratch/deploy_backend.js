const { Client } = require('ssh2');
const conn = new Client();
conn.on('ready', () => {
  const commands = `
    cd /opt/buildstart-calling-agent && 
    docker run --rm -v "$PWD":/usr/src/app -w /usr/src/app golang:1.26.4 go build -o buildstart-calling-server ./cmd/server && 
    systemctl restart buildstart-calling-agent.service && 
    systemctl status buildstart-calling-agent.service --no-pager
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
