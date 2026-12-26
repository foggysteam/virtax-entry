// A small web app with live WebSockets and no library, so that all of its state is in this one process: who is connected, each
// client's own counter, and a timer per client. Node keeps its timers on the monotonic clock.
const http = require("http"), crypto = require("crypto"), fs = require("fs");
const secret = crypto.randomBytes(4).toString("hex"), kernel = () => fs.readFileSync("/proc/sys/kernel/osrelease", "utf8").trim();
const frame = (text) => {
  const body = Buffer.from(text);
  return Buffer.concat([body.length < 126 ? Buffer.from([0x81, body.length]) : Buffer.from([0x81, 126, body.length >> 8, body.length & 255]), body]);
};
let messages = 0;
const everyone = new Set();
const server = http.createServer((q, r) => { messages++; r.end(JSON.stringify({ secret, messages, clients: everyone.size, kernel: kernel() })); });
server.on("upgrade", (q, socket) => {
  const accept = crypto.createHash("sha1").update(q.headers["sec-websocket-key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest("base64");
  socket.write(`HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`);
  socket.setNoDelay(true);
  everyone.add(socket);
  let ticks = 0, said = 0, rest = Buffer.alloc(0);
  const timer = setInterval(() => socket.write(frame(JSON.stringify({ tick: ++ticks, secret, kernel: kernel() }))), 50);
  socket.on("data", (more) => {
    rest = Buffer.concat([rest, more]);
    // Short masked text frames, which is all the test's client sends.
    while (rest.length >= 6 && rest.length >= 6 + (rest[1] & 127)) {
      const size = rest[1] & 127, mask = rest.subarray(2, 6), body = Buffer.from(rest.subarray(6, 6 + size)).map((b, i) => b ^ mask[i & 3]);
      rest = rest.subarray(6 + size);
      messages++;
      socket.write(frame(JSON.stringify({ echo: body.toString(), said: ++said, secret, kernel: kernel() })));
    }
  });
  const gone = () => { clearInterval(timer); everyone.delete(socket); socket.destroy(); };
  socket.on("close", gone); socket.on("error", gone);
});
server.listen(8080);
