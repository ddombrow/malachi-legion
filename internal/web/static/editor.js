// Markdown editors for the boxes people write prose in. OverType
// (overtype.min.js, MIT, v2.9.0) draws highlighted markdown over a textarea
// of its own.
//
// A template marks such a box as
//
//   <textarea class="md" data-bind:x ...></textarea>
//   <div id="x-editor" class="md-editor" data-ignore data-ignore-morph></div>
//
// The textarea stays the one Datastar binds; once the editor is up, CSS
// hides it, and edits are copied both ways: the editor's into the textarea
// (as input events, so the signal follows), the signal's (say, cleared
// after a decision) back into the editor. The editor's box is in the
// template, so morphs keep it; data-ignore-morph stops them redrawing it.
// Boxes patched in later get their editors too. If OverType did not load,
// the plain textareas are left as they were.
(function () {
  var v = function (name) { return 'var(--' + name + ')'; };
  // Colors are CSS values, so legion's own variables carry light and dark.
  var theme = {
    name: 'legion',
    colors: {
      bgPrimary: v('panel'), bgSecondary: v('panel'),
      text: v('ink'), textPrimary: v('ink'), textSecondary: v('muted'),
      h1: v('accent'), h2: v('accent'), h3: v('accent'),
      strong: v('ink'), em: v('ink'), del: v('muted'),
      link: v('accent'), code: v('ink'), codeBg: 'rgba(127, 127, 127, 0.15)',
      blockquote: v('muted'), hr: v('muted'),
      syntaxMarker: v('muted'), syntax: v('muted'),
      cursor: v('accent'), selection: 'rgba(124, 150, 255, 0.3)',
      listMarker: v('accent'), rawLine: v('muted'),
      border: v('line'), hoverBg: v('bg'), primary: v('accent'),
      toolbarBg: v('panel'), toolbarIcon: v('muted'),
      toolbarHover: v('bg'), toolbarActive: v('bg'),
      placeholder: v('muted')
    },
    previewColors: {
      text: v('ink'), h1: 'inherit', h2: 'inherit', h3: 'inherit',
      strong: 'inherit', em: 'inherit', link: v('accent'), code: v('ink'),
      codeBg: 'rgba(127, 127, 127, 0.15)', blockquote: v('muted'),
      hr: v('muted'), bg: 'transparent'
    }
  };

  var editors = []; // {host, ed}

  // source is the host's textarea, looked up each time: a morph may have
  // replaced it.
  function source(host) {
    var t = host.previousElementSibling;
    return t && t.tagName === 'TEXTAREA' && t.classList.contains('md') ? t : null;
  }

  function attach(host) {
    var src = source(host);
    if (!src || host.classList.contains('md-ready')) return;
    var rows = parseInt(src.getAttribute('rows'), 10) || 3;
    var made = new window.OverType(host, {
      value: src.value,
      placeholder: src.placeholder,
      theme: theme,
      fontSize: '13px',
      toolbar: true,
      autoResize: true,
      minHeight: Math.max(70, rows * 21 + 20) + 'px',
      maxHeight: '60vh',
      spellcheck: true,
      onChange: function (value) {
        var t = source(host);
        if (!t || t.value === value) return;
        t.value = value;
        t.dispatchEvent(new Event('input', { bubbles: true })); // to the signal
      },
      onKeydown: function (e, ed) {
        // Ctrl+Enter presses the box's submit button, if it names one.
        var t = source(host), sel = t && t.getAttribute('md-submit');
        if (sel && (e.ctrlKey || e.metaKey) && e.key === 'Enter') {
          e.preventDefault();
          var b = document.querySelector(sel);
          if (ed.getValue().trim() && b && !b.disabled) b.click();
        }
      }
    });
    if (!made || !made[0]) return;
    editors.push({ host: host, ed: made[0] });
    host.classList.add('md-ready');
  }

  // sync copies each textarea into its editor where they differ: the
  // signal changed from outside the editor.
  function sync() {
    editors = editors.filter(function (e) { return e.host.isConnected; });
    editors.forEach(function (e) {
      var t = source(e.host);
      if (t && t.value !== e.ed.getValue()) e.ed.setValue(t.value);
    });
  }

  function scan() {
    document.querySelectorAll('.md-editor:not(.md-ready)').forEach(attach);
    sync();
  }

  function init() {
    if (!window.OverType) return;
    scan();
    // Datastar updates bound textareas after it patches signals; look once
    // it has.
    document.addEventListener('datastar-signal-patch', function () { setTimeout(sync, 0); });
    // Patches can bring new boxes; the editors' own redraws, on every
    // keystroke, cannot.
    new MutationObserver(function (ms) {
      for (var i = 0; i < ms.length; i++) {
        if (!(ms[i].target.closest && ms[i].target.closest('.md-editor'))) { scan(); return; }
      }
    }).observe(document.body, { childList: true, subtree: true });
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();
