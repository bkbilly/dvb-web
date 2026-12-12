// Minimal Service Worker for PWA installability.
// Live streams and API calls bypass caching completely.
self.addEventListener('install', () => {
  self.skipWaiting();
});

self.addEventListener('activate', (event) => {
  event.waitUntil(self.clients.claim());
});

self.addEventListener('fetch', () => {
  // Pass-through to network so live TV streams and APIs are never buffered/cached.
});
