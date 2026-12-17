import test from 'node:test';
import assert from 'node:assert/strict';
import { steamLine, shownAtSteam, rowSorter, COLUMNS, SORT_KEYS, formatMoney } from '../static/js/deals.js';

const eur = (c) => formatMoney(c, 'EUR');

test('steamLine shows Steam’s price when the price shown is at another shop', () => {
  assert.equal(steamLine({ price: 900, shop: 'GOG', currency: 'EUR', steam_price: 1200, steam_cut: 20 }), `Steam ${eur(1200)} (-20%)`);
  assert.equal(steamLine({ price: 900, shop: 'GOG', currency: 'EUR', steam_price: 1500, steam_cut: 0 }), `Steam ${eur(1500)}`);
  assert.equal(steamLine({ price: 900, shop: 'Steam', currency: 'EUR', steam_price: 900, steam_cut: 40 }), '', 'already Steam’s price');
  assert.equal(steamLine({ price: 900, shop: 'GOG', currency: 'EUR', steam_price: null }), '', 'not on Steam');
  assert.equal(steamLine({ price: null, shop: null, currency: 'EUR', steam_price: 1500, steam_cut: 0 }), `Steam ${eur(1500)}`, 'no other shop lists it');
  assert.equal(steamLine(null), '');
});

test('shownAtSteam', () => {
  assert.equal(shownAtSteam({ price: 1, shop: 'steam' }), true);
  assert.equal(shownAtSteam({ price: null, shop: 'Steam' }), false);
  assert.equal(shownAtSteam({ price: 1, shop: 'Steam Deck Store' }), false);
});

test('the Steam column sorts cheapest first, games not on Steam last', () => {
  assert.ok(COLUMNS.findIndex((c) => c.key === 'steam') === COLUMNS.findIndex((c) => c.key === 'price') + 1);
  assert.ok(SORT_KEYS.some((k) => k.key === 'steam'));
  const rows = [{ t: 'A', p: { steam_price: null } }, { t: 'B', p: { steam_price: 1500 } }, { t: 'C', p: { steam_price: 500 } }];
  assert.deepEqual([...rows].sort(rowSorter('steam', 1, (r) => r.t)).map((r) => r.t), ['C', 'B', 'A']);
});
