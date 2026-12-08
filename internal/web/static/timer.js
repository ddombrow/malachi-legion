// Live elapsed time for a running step. Every time.elapsed[data-started]
// on the page shows how long ago its start was, counted up once a second.
// One interval serves all of them and reads the DOM on each tick, so
// elements that SSE patches in or out are picked up without bookkeeping.
(function () {
  // format writes seconds the way Go's time.Duration does after rounding
  // to the second: 42s, 1m0s, 3m15s, 1h2m3s.
  function format(sec) {
    var h = Math.floor(sec / 3600);
    var m = Math.floor((sec % 3600) / 60);
    var s = sec % 60;
    if (h > 0) return h + 'h' + m + 'm' + s + 's';
    if (m > 0) return m + 'm' + s + 's';
    return s + 's';
  }

  function tick() {
    var els = document.querySelectorAll('time.elapsed[data-started]');
    for (var i = 0; i < els.length; i++) {
      var startMs = Date.parse(els[i].getAttribute('data-started'));
      if (isNaN(startMs)) continue;
      var sec = Math.max(0, Math.floor((Date.now() - startMs) / 1000));
      els[i].textContent = format(sec);
    }
  }

  document.addEventListener('DOMContentLoaded', tick);
  tick();
  setInterval(tick, 1000);
})();
