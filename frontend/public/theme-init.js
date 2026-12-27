// Applies a saved theme before the first paint, so the page doesn't flash.
// A file rather than an inline script, so it works under `script-src 'self'`.
// With no saved choice, CSS follows the operating system by itself.
// Keep the key in step with src/lib/theme.ts.
(function () {
  try {
    var theme = localStorage.getItem('fishhawk-theme');
    if (theme === 'light' || theme === 'dark') {
      document.documentElement.setAttribute('data-theme', theme);
    }
  } catch {
    // Storage is blocked: follow the operating system.
  }
})();
