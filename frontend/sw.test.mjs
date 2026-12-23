import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';

const source = await readFile(new URL('./src/sw.js', import.meta.url), 'utf8');
const origin = 'https://example.org';

function worker(cache, fetch) {
    const handlers = {};
    vm.runInNewContext(source, {
        URL, console, fetch, SHELL_PATHS: ['/', '/proxy/assets/favicon.svg'],
        caches: { open: async () => cache },
        self: {
            location: { origin },
            addEventListener(type, handler) { handlers[type] = handler; },
        },
    });
    return (path, method = 'GET') => {
        const event = {
            request: new Request(new URL(path, origin), { method }),
            waitUntil(promise) { this.updated = promise; },
            respondWith(promise) { this.response = promise; },
        };
        handlers.fetch(event);
        return event;
    };
}

test('通信完了を待たず保存済みのトップを返し、次回は更新版を返す', async () => {
    let stored = new Response('old');
    let finish;
    const network = new Promise(resolve => { finish = resolve; });
    const dispatch = worker({
        match: () => stored.clone(),
        put: (_, value) => { stored = value; },
    }, () => network);
    const first = dispatch('/');
    assert.equal(await (await first.response).text(), 'old');
    finish(new Response('new'));
    await first.updated;
    const second = dispatch('/');
    assert.equal(await (await second.response).text(), 'new');
    await second.updated;
});

test('未保存時は通信結果を返し、エラーでは上書きしない', async () => {
    let writes = 0;
    const dispatch = worker({ match: () => undefined, put: () => writes++ },
        async () => new Response('error', { status: 502 }));
    const event = dispatch('/proxy/assets/favicon.svg');
    assert.equal((await event.response).status, 502);
    await event.updated;
    assert.equal(writes, 0);
});

test('プロキシ結果、クエリ付き URL、外部サイトと POST は処理しない', () => {
    const dispatch = worker({}, assert.fail);
    for (const path of ['/proxy?url=https://example.com', '/?q=search', 'https://other.example/', '/healthz']) {
        assert.equal(dispatch(path).response, undefined);
    }
    assert.equal(dispatch('/', 'POST').response, undefined);
});
