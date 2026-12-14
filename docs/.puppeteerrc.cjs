const isCI = !!process.env.VERCEL_ENV

if (!isCI) {
  // just use the default configuration on non vercel CI environments
  return {}
}

/**
 * @type {import("puppeteer").Configuration}
 */
module.exports = {
  cacheDirectory: '/vercel/.cache/puppeteer',
  executablePath:
    '/vercel/.cache/puppeteer/chrome/linux-159.0.8154.59/chrome-linux64/chrome',
  chrome: {
    skipDownload: true,
  },
  args: ['--no-sandbox', '--disable-setuid-sandbox', '--disable-dev-shm-usage'],
}
