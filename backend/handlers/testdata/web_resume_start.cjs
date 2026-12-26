const assert = require('node:assert/strict');
const fs = require('node:fs');
const test = require('node:test');
const vm = require('node:vm');

const html = fs.readFileSync(process.env.MEDIASTORM_PLAYER_HTML, 'utf8');
const script = [...html.matchAll(/<script>([\s\S]*?)<\/script>/g)].at(-1)[1];

// A player attached to a stable copy that is to start at `start`; its video
// stays at 0 until the test moves it, as before the first segment is buffered.
function player(start) {
  const video = {
    currentTime: 0, paused: false, readyState: 0, listeners: {},
    addEventListener(name, fn) { this.listeners[name] = fn; },
    canPlayType() { return ''; },
  };
  class Hls {
    static isSupported() { return true; }
    static Events = {};
    constructor(config) { this.config = config; this.loads = []; }
    loadSource() {}
    attachMedia() {}
    on() {}
    destroy() {}
    startLoad(position) { this.loads.push(position); }
  }
  const restarts = [];
  const context = vm.createContext({
    URL, URLSearchParams, setTimeout, clearTimeout, setInterval: () => 0, clearInterval() {},
    window: { Hls, location: { search: '', origin: 'http://test' }, addEventListener() {}, setTimeout, localStorage: { getItem() { return null; } } },
    document: { addEventListener() {}, getElementById(id) { return id === 'webPlayer' ? video : null; }, querySelectorAll() { return []; } },
    console: { info() {}, warn() {}, error() {} },
    Hls, video, start,
    restart: async (options) => { restarts.push(options.startOffset); },
  });
  vm.runInContext(script, context);
  const run = (code) => vm.runInContext(code, context);
  run(`
    playbackMeta = { mediaType: 'movie' };
    sourcePath = '/webdav/first.mkv';
    hlsSessionId = 'session';
    hlsDuration = 8902;
    webPlayerDebugLog = () => {};
    updateControls = () => {};
    setStatus = () => {};
    renderHeader = () => {};
    sendWebPlayerProgress = () => Promise.resolve(null);
    waitForWebPlayerUsable = async () => {};
    startWebMigrationProbation = () => {};
    loadWebMigrationBadStreams = async () => [];
    startWebPlayerFromSource = restart;
    attachWebPlayer(video, '/playlist.m3u8', { startPosition: applySessionTimeline({ stableCopy: true, startOffset: start }, start) });
  `);
  return { run, video, restarts };
}

function withCandidate(p, webdavPath) {
  p.run(`
    webPlayerMigrationState = { prequeueId: 'pq', candidates: [{ title: 'First' }, { title: 'Second' }], attempted: new Set([0]), attemptedKeys: new Set() };
    apiCall = async (path) => path === '/playback/resolve' ? { webdavPath: ${JSON.stringify(webdavPath)} } : { videoStreams: [{}] };
  `);
}

test('a stream switch before the first segment keeps the resume point', async () => {
  const p = player(2332);
  withCandidate(p, '/webdav/second.mkv');
  assert.equal(await p.run(`migrateWebStream('sustained-buffering')`), true);
  assert.deepEqual(p.restarts, [2330]);
});

test('without a usable replacement the original restarts at the resume point', async () => {
  const p = player(2332);
  withCandidate(p, '');
  assert.equal(await p.run(`migrateWebStream('sustained-buffering')`), false);
  assert.deepEqual(p.restarts, [2332]);
});

test('the video position counts once playback reached its start', () => {
  const p = player(2332);
  assert.equal(p.run('currentAbsoluteTime()'), 2332);
  p.video.currentTime = 2333;
  assert.equal(p.run('currentAbsoluteTime()'), 2333);
  p.video.currentTime = 0;
  assert.equal(p.run('currentAbsoluteTime()'), 0, 'rewinding to the beginning is no pending start');
});

test('a seek before the start moves the start', async () => {
  for (const target of [600, 5000, 0]) {
    const p = player(2332);
    await p.run(`seekWebPlayer(${target})`);
    assert.equal(p.run('currentAbsoluteTime()'), target);
    assert.deepEqual([...p.run('hlsInstance.loads')], [target]);
    assert.equal(p.run('hlsInstance.config.startPosition'), target);
  }
});

test('a seek after the start moves the video', async () => {
  const p = player(2332);
  p.video.currentTime = 2400;
  await p.run('seekWebPlayer(600)');
  assert.equal(p.video.currentTime, 600);
  assert.equal(p.run('hlsInstance.loads.length'), 0);
});
