// Runs the Go simulator off the main thread.
importScripts('wasm_exec.js');

const ready = new Promise((resolve, reject) => {
  self.atlasReady = resolve;
  (async () => {
    const response = await fetch('sim.wasm');
    if (!response.ok) throw new Error(`simulator download failed (${response.status})`);
    const go = new Go();
    const { instance } = await WebAssembly.instantiate(await response.arrayBuffer(), go.importObject);
    go.run(instance);
  })().catch(reject);
});

const call = (name, ...args) => new Promise(resolve => self[name](...args, json => resolve(JSON.parse(json))));

let latest = 0;
self.onmessage = async ({ data: job }) => {
  latest = job.id;
  try {
    await ready;
    if (job.seed !== undefined) {
      postMessage({ id: job.id, done: true, run: await call('atlasRun', job.seed, job.without) });
      return;
    }
    let ran = 0, failed = 0, shortest = null;
    while (ran < job.count) {
      const part = await call('atlasSearch', job.without, job.from + ran, Math.min(100, job.count - ran));
      ran += part.ran;
      failed += part.failed;
      if (part.shortest && (!shortest || part.shortest.steps.length < shortest.steps.length)) shortest = part.shortest;
      // Let a newer request in; it replaces this one.
      await new Promise(resolve => setTimeout(resolve));
      if (latest !== job.id) return;
      postMessage({ id: job.id, ran, failed, done: ran >= job.count, run: ran >= job.count ? shortest : null });
    }
  } catch (error) {
    postMessage({ id: job.id, error: String(error.message || error) });
  }
};
