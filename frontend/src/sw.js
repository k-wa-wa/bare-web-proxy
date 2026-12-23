// 対象はビルド時に列挙したトップと自前素材だけに限定する。
const cacheName = 'bwproxy-shell-v1';
const paths = new Set(SHELL_PATHS);

self.addEventListener('install', event => {
    event.waitUntil(caches.open(cacheName).then(cache => cache.addAll(['/', '/proxy/assets/favicon.svg', '/proxy/assets/site.webmanifest'])));
});

self.addEventListener('activate', event => event.waitUntil(self.clients.claim()));

self.addEventListener('fetch', event => {
    const { request } = event;
    const url = new URL(request.url);
    if (request.method !== 'GET' || url.origin !== self.location.origin ||
        url.search || !paths.has(url.pathname)) return;

    const cached = caches.open(cacheName).then(cache => cache.match(request))
        .catch(error => console.warn('トップのキャッシュ参照失敗', error));
    const network = fetch(request);
    event.waitUntil(network.then(async response => {
        if (response.status === 200 && !response.redirected) {
            const copy = response.clone();
            const cache = await caches.open(cacheName);
            await cache.put(request, copy);
        }
    }).catch(error => console.warn('トップの更新失敗', error)));
    event.respondWith(cached.then(hit => hit || network));
});
