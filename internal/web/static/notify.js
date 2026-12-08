// Browser notifications for items that need a human, and the tab title's
// count of them. The server sends attention with legionNotify and the count
// with legionSetWaiting, both as scripts on the live stream. Permission is
// asked for only when the user clicks the control, never on load.
(function () {
  var supported = typeof Notification !== 'undefined';
  var baseTitle = 'legion';

  function control() { return document.getElementById('notify'); }

  // render shows the control in the state the browser's permission is in.
  function render() {
    var box = control();
    if (!box) return;
    var button = document.getElementById('notify-on');
    var status = document.getElementById('notify-status');
    var text = '';
    button.style.display = 'none';
    if (!supported) {
      text = 'Notifications are not supported in this browser.';
    } else if (Notification.permission === 'denied') {
      text = 'Notifications are blocked. Allow them in the browser’s site settings.';
    } else if (Notification.permission === 'granted') {
      text = 'Notifications are on.';
    } else {
      button.style.display = '';
    }
    status.textContent = text;
    status.style.display = text ? '' : 'none';
  }

  // legionRequestNotifications is the control's click handler: the only
  // place permission is requested.
  window.legionRequestNotifications = function () {
    if (!supported) return render();
    Notification.requestPermission().then(render, render);
  };

  // legionNotify shows an item's attention as a browser notification. Its
  // click brings the window forward and opens the item.
  window.legionNotify = function (att) {
    if (!supported || Notification.permission !== 'granted' || !att) return;
    var body = [att.project, att.need].filter(Boolean).join(' · ');
    var n = new Notification(att.title || 'legion', { body: body, tag: att.itemID });
    n.onclick = function () {
      window.focus();
      window.location.href = att.url;
      n.close();
    };
  };

  // legionSetWaiting shows how many items wait on a human in the tab title.
  window.legionSetWaiting = function (n) {
    document.title = n > 0 ? '(' + n + ') ' + baseTitle : baseTitle;
  };

  document.addEventListener('DOMContentLoaded', render);
})();
