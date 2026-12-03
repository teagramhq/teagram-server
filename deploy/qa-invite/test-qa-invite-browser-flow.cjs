'use strict';

const assert = require('node:assert/strict');
const {randomBytes} = require('node:crypto');
const {readFileSync, writeFileSync} = require('node:fs');
const {createServer} = require('node:https');
const {createRequire} = require('node:module');
const {connect: tcpConnect} = require('node:net');
const {join} = require('node:path');
const {connect: tlsConnect} = require('node:tls');

const webRoot = process.env.REAL_CLIENT_WEB_ROOT;
const site = process.env.QA_INVITE_SITE;
const username = process.env.QA_INVITE_USERNAME;
const password = process.env.QA_INVITE_PASSWORD;
const profileRoot = process.env.QA_INVITE_PROFILE_ROOT;
const probeCert = process.env.QA_INVITE_PROBE_CERT;
const probeKey = process.env.QA_INVITE_PROBE_KEY;
const caCert = process.env.QA_INVITE_CA_CERT;
const addressProbeID = process.env.QA_INVITE_ADDRESS_PROBE_ID;
const streamProbeFile = process.env.QA_INVITE_STREAM_PROBE_FILE;
const expectedDiscovery = {
  mtproto: {endpoint: 'teagram-demo.incus:443'},
  websocket: {endpoint: 'wss://teagram-demo.incus/apiws'}
};

if(!webRoot || !site || !username || !password || !profileRoot || !probeCert || !probeKey || !caCert || !addressProbeID || !streamProbeFile) {
  throw new Error('QA invite browser test inputs are incomplete');
}

const {chromium} = createRequire(join(webRoot, 'package.json'))('@playwright/test');

function waitForClose(socket, timeoutMs, message) {
  return new Promise((resolve, reject) => {
    let timer;
    const onError = () => {};
    const finish = (error) => {
      clearTimeout(timer);
      socket.off('close', onClose);
      socket.off('error', onError);
      if(error) reject(error);
      else resolve(Date.now());
    };
    const onClose = () => finish();
    timer = setTimeout(() => finish(new Error(message)), timeoutMs);
    socket.once('close', onClose);
    socket.on('error', onError);
  });
}

async function connectToQaEdge() {
  const socket = tcpConnect({host: '127.0.0.1', port: 443});
  await new Promise((resolve, reject) => {
    const onConnect = () => {
      socket.off('error', onError);
      resolve();
    };
    const onError = (error) => {
      socket.off('connect', onConnect);
      reject(error);
    };
    socket.once('connect', onConnect);
    socket.once('error', onError);
  });
  return socket;
}

async function verifySilentClientTimeout() {
  const socket = await connectToQaEdge();
  const sourcePort = socket.localPort;
  const connectedAt = Date.now();
  try {
    const closedAt = await waitForClose(socket, 7000, 'silent client was not closed by the five-second classification timeout');
    const elapsed = closedAt - connectedAt;
    assert.ok(elapsed >= 4500 && elapsed <= 6500, `silent client closed after ${elapsed}ms, outside the five-second timeout window`);
    return sourcePort;
  } finally {
    socket.destroy();
  }
}

async function verifyRawBytesRoute() {
  const socket = await connectToQaEdge();
  const sourcePort = socket.localPort;
  socket.on('error', () => {});
  try {
    socket.write(Buffer.from([0xef, 1, 0, 0, 0]));
    await new Promise((resolve) => setTimeout(resolve, 250));
    return sourcePort;
  } finally {
    socket.destroy();
  }
}

async function verifyStreamRouting() {
  const rawSourcePort = await verifyRawBytesRoute();
  const silentSourcePort = await verifySilentClientTimeout();
  writeFileSync(streamProbeFile, JSON.stringify({rawSourcePort, silentSourcePort}), {mode: 0o600});
}

async function rejectOutsideCertificate() {
  const server = createServer({cert: readFileSync(probeCert), key: readFileSync(probeKey)}, (_request, response) => response.end('unexpected'));
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolve);
  });
  let context;
  try {
    context = await chromium.launchPersistentContext(join(profileRoot, 'constraint-probe'), {
      headless: true,
      args: ['--host-resolver-rules=MAP outside-qa.invalid 127.0.0.1', '--no-proxy-server']
    });
    const page = context.pages()[0] || await context.newPage();
    await assert.rejects(page.goto(`https://outside-qa.invalid:${server.address().port}/`, {timeout: 30_000}),
      /ERR_CERT_(?:INVALID|NAME_CONSTRAINT_VIOLATION)/);
  } finally {
    try {
      if(context) await context.close();
    } finally {
      await new Promise((resolve, reject) => server.close((error) => error ? reject(error) : resolve()));
    }
  }
}

async function verifySpoofedClientAddress() {
  const socket = tlsConnect({
    host: '127.0.0.1',
    port: 443,
    servername: 'teagram-demo.incus',
    ca: readFileSync(caCert)
  });
  try {
    await new Promise((resolve, reject) => {
      socket.once('secureConnect', resolve);
      socket.once('error', reject);
    });
    const response = new Promise((resolve, reject) => {
      let data = '';
      const timer = setTimeout(() => reject(new Error('WebSocket upgrade response timed out')), 10_000);
      const onData = (chunk) => {
        data += chunk.toString('latin1');
        const end = data.indexOf('\r\n\r\n');
        if(end < 0) return;
        clearTimeout(timer);
        socket.off('data', onData);
        resolve(data.slice(0, end));
      };
      socket.on('data', onData);
      socket.once('error', (error) => {
        clearTimeout(timer);
        reject(error);
      });
    });
    socket.write([
      `GET /apiws?client-address-probe=${addressProbeID} HTTP/1.1`,
      'Host: teagram-demo.incus',
      'Connection: Upgrade',
      'Upgrade: websocket',
      'Sec-WebSocket-Version: 13',
      `Sec-WebSocket-Key: ${randomBytes(16).toString('base64')}`,
      'Origin: https://teagram-demo.incus',
      'CF-Connecting-IP: 203.0.113.99',
      '',
      ''
    ].join('\r\n'));
    assert.match(await response, /^HTTP\/1\.1 101(?:\s|$)/, 'spoofed-header WebSocket did not upgrade through the TLS edge');
  } finally {
    socket.destroy();
  }
}

async function waitForChats(page, timeout = 45_000) {
  await page.waitForFunction(() => {
    const chats = document.querySelector('#page-chats');
    return chats && getComputedStyle(chats).display !== 'none' && document.querySelector('#new-menu');
  }, null, {timeout});
}

async function signInOnce(attempt) {
  const profile = join(profileRoot, `attempt-${attempt}`);
  const context = await chromium.launchPersistentContext(profile, {
    headless: true,
    args: ['--host-resolver-rules=MAP teagram-demo.incus 127.0.0.1']
  });
  try {
    const page = context.pages()[0] || await context.newPage();
    const response = await page.goto(site, {waitUntil: 'domcontentloaded', timeout: 30_000});
    assert.equal(response?.status(), 200, 'QA Web artifact did not load over trusted TLS');

    const endpoints = await page.evaluate(async() => {
      const [deploymentResponse, discoveryResponse] = await Promise.all([
        fetch('/teagram-config.json', {cache: 'no-store'}),
        fetch('/.well-known/teagramd/client', {cache: 'no-store'})
      ]);
      if(!deploymentResponse.ok || !discoveryResponse.ok) throw new Error('QA config discovery request failed');
      return {
        deployment: await deploymentResponse.json(),
        discovery: await discoveryResponse.json()
      };
    });
    assert.equal(endpoints.deployment.server, 'teagram-demo.incus', 'Web configuration did not select the QA invite host');
    assert.equal(endpoints.deployment.autoGuest, false, 'Web configuration unexpectedly enabled guest accounts');
    assert.equal(endpoints.discovery.mtproto?.endpoint, expectedDiscovery.mtproto.endpoint, 'QA MTProto discovery endpoint changed');
    assert.equal(endpoints.discovery.websocket?.endpoint, expectedDiscovery.websocket.endpoint, 'QA WebSocket discovery endpoint changed');

    const userField = page.getByRole('textbox', {name: 'Username', exact: true});
    await userField.waitFor({state: 'visible', timeout: 30_000});
    await userField.fill(username);
    await userField.press('Enter');

    const passwordField = page.locator('#auth-pages input[name="notsearch_password"]');
    await passwordField.waitFor({state: 'visible', timeout: 30_000});
    await passwordField.fill(password);
    await passwordField.press('Enter');
    await waitForChats(page);

    const authenticated = await page.evaluate(() => {
      const chats = document.querySelector('#page-chats');
      return Boolean(chats && getComputedStyle(chats).display !== 'none' && document.querySelector('#new-menu'));
    });
    assert.equal(authenticated, true, 'Web sign-in did not reach the inbox');
  } finally {
    await context.close();
  }
}

(async() => {
  await verifyStreamRouting();
  await rejectOutsideCertificate();
  await verifySpoofedClientAddress();
  for(let attempt = 1; attempt <= 3; attempt += 1) {
    await signInOnce(attempt);
  }
  process.stdout.write('Raw MTProto bytes routed promptly; a silent client closed at the five-second timeout; Chromium rejected an out-of-scope certificate; the TLS edge upgraded a spoofed-header WebSocket; three trusted QA Web sign-ins reached the inbox\n');
})().catch((error) => {
  process.stderr.write(`QA invite browser flow failed: ${error?.message || 'unknown browser failure'}\n`);
  process.exitCode = 1;
});
