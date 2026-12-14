import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  checkStateStore,
  STATE_STORE_METHODS,
  STATE_STORE_OPTIONAL_METHODS,
  StateStore,
} from '../lib/state-base.mjs';

test('every inherited state operation fails explicitly with its own name until an adapter implements it', async () => {
  class IncompleteAdapter extends StateStore {}
  const store = new IncompleteAdapter();
  for (const name of STATE_STORE_METHODS) {
    /** @type {unknown} */
    const method = Reflect.get(store, name);
    assert(typeof method === 'function', `${name} is a required SPI operation`);
    await assert.rejects(async () => { await Reflect.apply(method, store, []); }, {
      code: 'bad_store',
      message: `IncompleteAdapter does not implement ${name}`,
    });
  }
  assert.deepEqual(await store.health(), { ok: true });
  await store.close();
});

test('state SPI accepts optional hooks only when callable and permits unconfigured hooks', () => {
  const store = Object.fromEntries(STATE_STORE_METHODS.map(name => [name, () => undefined]));
  assert.equal(checkStateStore(store), store);
  for (const name of STATE_STORE_OPTIONAL_METHODS) {
    store[name] = undefined;
    assert.equal(checkStateStore(store), store);
    store[name] = null;
    assert.throws(() => checkStateStore(store), {
      code: 'bad_store',
      message: `Object has non-function optional members: ${name}`,
    });
    store[name] = () => undefined;
    assert.equal(checkStateStore(store), store);
  }
  assert.throws(() => checkStateStore(Object.create(null)), {
    code: 'bad_store', message: /^state store does not implement floor,/,
  });
  assert.throws(() => checkStateStore('storage'), {
    code: 'bad_store', message: 'state store must be an object',
  });
});
