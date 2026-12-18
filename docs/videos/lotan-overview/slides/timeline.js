// Lotan overview — one paused GSAP root timeline that HyperFrames seeks frame by frame.
// Every tween is placed at an absolute time derived from window.LOTAN_TIMING
// (slides/timing.js, generated from audio/audio-manifest.json). Pure function of
// timeline time: no setTimeout, Date.now, Math.random or fetch.
(function () {
  "use strict";
  var T = window.LOTAN_TIMING;
  var tl = gsap.timeline({ paused: true });
  var FADE = 0.3;
  var TYPE_CPS = 28; // typed characters per second
  var STAGGER = 0.12; // stdout line reveal stagger

  function at(t0, dur, frac) {
    return t0 + dur * frac;
  }

  // Simulated terminal: type each command, then reveal its output lines.
  function terminal(pre, t0, dur) {
    var lines = pre.querySelectorAll(".ln");
    var t = t0 + 0.6;
    var lastCmd = null;
    lines.forEach(function (ln) {
      if (ln.classList.contains("cmd")) {
        var cmd = ln.getAttribute("data-cmd");
        var typed = ln.querySelector(".typed");
        var caret = ln.querySelector(".caret");
        var state = { n: 0 };
        if (lastCmd) {
          tl.set(lastCmd, { opacity: 0 }, t);
          t += 0.5;
        }
        tl.set(caret, { opacity: 1 }, t - 0.4);
        tl.to(
          state,
          {
            n: cmd.length,
            duration: cmd.length / TYPE_CPS,
            ease: "none",
            onUpdate: function () {
              typed.textContent = cmd.slice(0, Math.floor(state.n));
            },
          },
          t,
        );
        t += cmd.length / TYPE_CPS + 0.25;
        lastCmd = caret;
      } else {
        if (lastCmd) {
          tl.set(lastCmd, { opacity: 0 }, t);
          lastCmd = null;
        }
        tl.to(ln, { opacity: 1, duration: 0.15, ease: "none" }, t);
        t += STAGGER;
      }
    });
    // Static terminals (config files) have no command: show everything at once.
    if (!pre.querySelector(".ln.cmd")) {
      tl.to(lines, { opacity: 1, duration: 0.3 }, t0 + 0.4);
    }
  }

  function reveal(el, t) {
    if (el.tagName.toLowerCase() === "path") {
      var len = el.getTotalLength();
      gsap.set(el, { strokeDasharray: len, strokeDashoffset: len });
      tl.to(el, { strokeDashoffset: 0, duration: 0.5, ease: "power1.inOut" }, t);
    } else {
      tl.fromTo(el, { opacity: 0, y: 18 }, { opacity: 1, y: 0, duration: 0.4, ease: "power2.out" }, t);
    }
  }

  document.querySelectorAll("section[data-slide]").forEach(function (sec) {
    var id = sec.getAttribute("data-slide");
    var span = T.slides[id];
    if (!span) return;
    var t0 = span.start;
    var dur = span.end - span.start;

    tl.to(sec, { opacity: 1, duration: FADE, ease: "none" }, t0);
    tl.to(sec, { opacity: 0, duration: FADE, ease: "none" }, span.end - FADE);

    // Ordered reveals spread across the first 40% of the slide, so midpoints show complete content.
    var items = sec.querySelectorAll(".rv");
    if (items.length) {
      var step = Math.min(1.1, (dur * 0.4) / items.length);
      items.forEach(function (el, i) {
        reveal(el, t0 + 0.4 + i * step);
      });
    }

    sec.querySelectorAll(".terminal pre").forEach(function (pre) {
      terminal(pre, t0, dur);
    });

    // Timed state changes: show at data-at, hide at data-until (fractions of the slide).
    sec.querySelectorAll("[data-at]").forEach(function (el) {
      var a = parseFloat(el.getAttribute("data-at"));
      if (el.tagName.toLowerCase() === "mark") {
        tl.to(
          el,
          {
            backgroundColor: "rgba(88,166,255,0.22)",
            outlineColor: "#58a6ff",
            duration: 0.3,
          },
          at(t0, dur, a),
        );
        return;
      }
      gsap.set(el, { opacity: 0 });
      tl.to(el, { opacity: 1, duration: 0.3 }, at(t0, dur, a));
      var u = el.getAttribute("data-until");
      if (u !== null) {
        tl.to(el, { opacity: 0, duration: 0.2 }, at(t0, dur, parseFloat(u)));
      }
    });
  });

  // Usage throttle meter: usage climbs to 95%, panes shut down, then the window resets.
  (function () {
    var sec = document.querySelector('section[data-slide="throttle"]');
    var span = T.slides.throttle;
    if (!sec || !span) return;
    var t0 = span.start;
    var dur = span.end - span.start;
    var fill = sec.querySelector(".fill");
    var pct = sec.querySelector(".pct");
    var panes = sec.querySelectorAll(".panes .p");
    var meter = { v: 0 };
    function paint() {
      fill.style.width = meter.v.toFixed(1) + "%";
      pct.textContent = String(Math.round(meter.v));
    }
    tl.set(meter, { v: 0, onUpdate: paint, onComplete: paint }, 0);
    tl.to(meter, { v: 70, duration: dur * 0.25, ease: "none", onUpdate: paint }, at(t0, dur, 0.1));
    tl.to(meter, { v: 95, duration: dur * 0.15, ease: "none", onUpdate: paint }, at(t0, dur, 0.35));
    tl.to(meter, { v: 4, duration: 0.8, ease: "power2.out", onUpdate: paint }, at(t0, dur, 0.72));
    // fewer panes as the rate climbs (two at a time), all closed at 95%
    var off = { borderColor: "#243040", backgroundColor: "rgba(36,48,64,0.25)", duration: 0.3 };
    var on = { borderColor: "#3fb950", backgroundColor: "rgba(63,185,80,0.12)", duration: 0.3 };
    tl.to([panes[5], panes[4]], off, at(t0, dur, 0.3));
    tl.to([panes[3], panes[2]], off, at(t0, dur, 0.4));
    tl.to([panes[1], panes[0]], Object.assign({}, off, { borderColor: "#f85149" }), at(t0, dur, 0.5));
    tl.to(panes, on, at(t0, dur, 0.78));
  })();

  tl.set({}, {}, T.total);
  window.__timelines = window.__timelines || {};
  window.__timelines["main"] = tl;
  tl.seek(0);
})();
