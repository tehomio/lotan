const tl = gsap.timeline({ paused: true });
tl.to('[data-slide="hook"]', { opacity: 1, duration: 0.3 });
window.__timelines = [tl];
