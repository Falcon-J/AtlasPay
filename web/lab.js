'use strict';
{
  const REPO = 'https://github.com/Falcon-J/AtlasPay/blob/main/';
  const COUNT = 2000;
  const DEFAULT_SEED = 2851; // a worker dies, a payment reply is lost, both orders still finish
  const OPTIONS = [
    { id: '', name: 'Keep everything on', risk: 'The code as it ships.' },
    { id: 'payment-key', name: 'Stable payment key', risk: 'Each retry looks like a new charge.', file: 'internal/payment/service.go', fix: 'every retry of an order reuses one payment key, and a unique index lets only the first insert win' },
    { id: 'request-key', name: 'Request key on checkout', risk: 'Pressing Buy again places a second order.', file: 'internal/order/service.go', fix: 'the Idempotency-Key header ties retries to the first order' },
    { id: 'unknown-outcome', name: 'Timeouts are not declines', risk: 'No answer is treated as “card refused”.', file: 'internal/common/saga/transient.go', fix: 'a timeout pauses the order until the real outcome is known' },
    { id: 'row-lock', name: 'Lock on the stock row', risk: 'Two workers read the same stock count.', file: 'internal/inventory/repository.go', fix: 'SELECT … FOR UPDATE makes the second worker wait for the first' },
    { id: 'settle-once', name: 'Deduct stock once', risk: 'Two workers finish the same order.', file: 'internal/inventory/repository.go', fix: 'only the worker that moves the reservation out of “reserved” may deduct' },
    { id: 'recovery', name: 'Recovery of stalled orders', risk: 'Nobody picks up abandoned work.', file: 'internal/order/service.go', fix: 'a recovery loop requeues any order whose worker stopped renewing its lease' },
  ];
  const LANES = { client: 'Shopper', api: 'Order API', worker1: 'Worker 1', worker2: 'Worker 2', inventory: 'Inventory', payment: 'Payment', card: 'Card network' };
  const laneIds = Object.keys(LANES);
  const $ = id => document.getElementById(id);
  const make = (tag, className, ...children) => {
    const node = document.createElement(tag);
    if (className) node.className = className;
    node.append(...children);
    return node;
  };
  const number = n => n.toLocaleString('en');

  $('options').append(...OPTIONS.map((option, i) => {
    const input = make('input');
    Object.assign(input, { type: 'radio', name: 'without', value: option.id, id: `without-${option.id || 'none'}`, checked: i === 0 });
    return make('label', 'option', input, make('b', '', option.name), make('small', '', option.risk));
  }));
  const chosen = () => document.querySelector('input[name=without]:checked').value;
  const optionFor = id => OPTIONS.find(option => option.id === id);

  let worker, job = 0, shown = null;
  function send(request) {
    if (!worker) {
      worker = new Worker('sim-worker.js');
      worker.onmessage = receive;
      worker.onerror = () => fail('The simulator could not start in this browser.');
    }
    worker.postMessage({ ...request, id: ++job });
  }

  function verdict(headline, detail, broken = false) {
    $('verdict').classList.toggle('broken', broken);
    $('headline').textContent = headline;
    $('detail').replaceChildren(...[detail].flat());
  }

  function fail(message) {
    verdict('The simulator did not load', [message + ' The same schedules run in ', link('the test suite', 'internal/sim/sim_test.go'), '.']);
  }

  function link(text, path) {
    const a = make('a', '', text);
    a.href = REPO + path;
    return a;
  }

  let pending = null; // what the user asked for, kept until the answer arrives
  function search(without) {
    pending = { without };
    if (shown) verdict('Looking for a schedule that breaks…', `0 of ${number(COUNT)} tried`);
    // A fresh range each time, so pressing the button again tries new schedules.
    send({ without, from: 1 + Math.floor(Math.random() * 1e6), count: COUNT });
  }
  function replay(seed, without) {
    pending = { without, seed };
    send({ seed, without });
  }

  function receive({ data }) {
    if (data.id !== job) return;
    if (data.error) return fail(data.error + '.');
    const { without } = pending;
    const option = optionFor(without);
    if (!data.done) {
      verdict('Looking for a schedule that breaks…', `${number(data.ran)} of ${number(COUNT)} tried, ${number(data.failed)} broken`);
      return;
    }
    if (pending.seed === undefined && !data.run) {
      verdict(`${number(data.ran)} schedules, none broke it`, without
        ? 'This one is rare. Run it again to try different schedules.'
        : 'Nobody was charged twice, no stock went missing and every order finished. Now remove a safeguard.');
      if (without && shown) { shown = null; $('trace').hidden = $('ledger').hidden = true; }
      return;
    }
    const { run } = data;
    const count = data.ran ? `Broke ${number(data.failed)} of ${number(data.ran)} schedules. This is the shortest. ` : '';
    if (run.violation) {
      const why = without
        ? [`${count}Normally ${option.fix}. `, link('See the code', option.file)]
        : [count + 'This is a bug in AtlasPay. Please report the link.'];
      verdict(run.violation, why, true);
    } else {
      const faults = run.faults === 1 ? '1 fault' : `${run.faults} faults`;
      verdict('Nothing broke', without
        ? `This schedule survives without the safeguard. Run ${number(COUNT)} to find one that does not.`
        : `${faults} injected, and every order still ended correctly. Remove a safeguard to see one that does not.`);
    }
    draw(run, without);
  }

  function draw(run, without) {
    shown = { seed: run.seed, without };
    history.replaceState(null, '', `#seed=${run.seed}${without ? `&without=${without}` : ''}`);
    $('ledger').hidden = $('trace').hidden = false;
    $('ledger').replaceChildren(...run.purchases.map(p => {
      const charged = p.charges === 0 ? 'not charged' : p.charges === 1 ? 'charged once' : p.charges === 2 ? 'charged twice' : `charged ${p.charges} times`;
      const orders = p.orders > 1 ? `${p.orders} orders, last one ` : 'order ';
      const card = p.declines ? ', with a card that will be declined' : '';
      return make('p', p.customer.toLowerCase(), `${p.customer} wants ${p.quantity}${card}: ${orders}${p.status}, ${charged}`);
    }), make('p', '', `Stock: ${run.stockStart} before, ${run.stockLeft} after`));

    $('trace-title').textContent = `Schedule ${run.seed}, step by step`;
    $('lanes').replaceChildren(make('div', '', ...Object.values(LANES).map(name => make('span', '', name))));
    $('steps').replaceChildren(...run.steps.map(row));
  }

  function row(step, i) {
    const li = make('li', `step is-${step.kind} ${(step.order || '').toLowerCase()}`);
    li.style.setProperty('--i', Math.min(i, 40));
    if (step.kind === 'violation') {
      li.append(make('p', 'say', step.text));
      return li;
    }
    const from = laneIds.indexOf(step.from), to = laneIds.indexOf(step.to);
    let shape = 'dot';
    if (from !== to) {
      const direction = to > from ? 'right' : 'left';
      shape = step.kind === 'fault' ? 'lost' : `${direction} ${step.kind}`;
    } else if (step.kind === 'fault') shape = 'cross';
    const mark = make('i', `mark ${shape}`);
    mark.style.setProperty('--from', Math.min(from, to));
    mark.style.setProperty('--span', Math.abs(to - from));
    const track = make('div', 'track', mark);
    track.setAttribute('aria-hidden', 'true');

    const who = step.order ? [make('b', '', step.order), ': '] : [];
    if (step.kind === 'call' && step.from === 'client') {
      li.append(track, make('p', 'say', make('b', '', step.order), ` ${step.text}`));
      return li;
    }
    const place = from === to ? `${LANES[step.from]} ` : step.kind === 'call' ? `${LANES[step.from]} asks ${LANES[step.to]} to ` : `${LANES[step.from]} answers `;
    const text = step.kind === 'fault' && from !== to ? sentence(step.text) : place + step.text;
    li.append(track, make('p', 'say', ...who, text));
    return li;
  }
  const sentence = text => text[0].toUpperCase() + text.slice(1);

  $('controls').addEventListener('submit', event => { event.preventDefault(); search(chosen()); });
  $('options').addEventListener('change', () => {
    search(chosen());
    // On a narrow screen the result sits below the options, out of sight.
    if (matchMedia('(max-width: 900px)').matches) $('verdict').scrollIntoView({ block: 'start' });
  });
  $('another').addEventListener('click', () => replay(1 + Math.floor(Math.random() * 1e6), chosen()));
  $('share').addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(location.href);
      $('share').textContent = 'Link copied';
    } catch {
      $('share').textContent = 'Copy it from the address bar';
    }
    setTimeout(() => { $('share').textContent = 'Copy link'; }, 2000);
  });

  function open() {
    const params = new URLSearchParams(location.hash.slice(1));
    const without = optionFor(params.get('without') || '') ? params.get('without') || '' : '';
    const seed = Number(params.get('seed'));
    $(`without-${without || 'none'}`).checked = true;
    replay(Number.isSafeInteger(seed) && seed > 0 ? seed : DEFAULT_SEED, without);
  }
  addEventListener('hashchange', open);
  open();
}
