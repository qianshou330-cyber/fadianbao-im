// Disabled upstream t.me/_websync_ telemetry for private FaDianBao deployment
export const forceWebsync = (_authed: boolean) => Promise.resolve();
export function stopWebsync() {}
export function startWebsync() {}
export function clearWebsync() {}
