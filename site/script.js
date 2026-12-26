'use strict';

const $ = selector => document.querySelector(selector);
const all = selector => Array.from(document.querySelectorAll(selector));
const locale = document.documentElement.lang.split('-')[0];
const t = (zh, en, ar, ko) => ({ zh, en, ar, ko })[locale] ?? en;
const reduced = matchMedia('(prefers-reduced-motion: reduce)');

// Filtered noise for the air rush and short mechanical taps. No audio before opt-in.
const sound = $('.sound');
let context, noise, master;
function effect(kind = 'tap') {
  if (sound.getAttribute('aria-pressed') !== 'true' || document.hidden) return;
  const now = context.currentTime;
  function burst(delay, attack, duration, startHz, endHz, volume, type) {
    const source = context.createBufferSource();
    source.buffer = noise;
    const filter = context.createBiquadFilter();
    const gain = context.createGain();
    const at = now + delay;
    filter.type = type;
    filter.frequency.setValueAtTime(startHz, at);
    filter.frequency.exponentialRampToValueAtTime(endHz, at + duration);
    gain.gain.setValueAtTime(0, at);
    gain.gain.linearRampToValueAtTime(volume, at + attack);
    gain.gain.exponentialRampToValueAtTime(.0001, at + duration);
    source.connect(filter).connect(gain).connect(master);
    source.start(at);
    source.stop(at + duration);
  }
  if (kind === 'warp') {
    burst(0, .38, 1.65, 320, 3400, .12, 'bandpass');
    burst(.31, .07, 2, 260, 38, 1.5, 'lowpass');
  } else {
    burst(0, .003, .075, 3200, 400, .105, 'bandpass');
    burst(.01, .005, .17, 550, 130, .24, 'lowpass');
  }
}
sound.addEventListener('click', async () => {
  try {
    if (!context) {
      context = new AudioContext();
      master = context.createGain();
      master.connect(context.destination);
      noise = context.createBuffer(1, context.sampleRate * 2, context.sampleRate);
      const samples = noise.getChannelData(0);
      for (let i = 0; i < samples.length; i++) samples[i] = Math.random() * 2 - 1;
    }
    await context.resume();
    const on = sound.getAttribute('aria-pressed') !== 'true';
    master.gain.setTargetAtTime(on ? .85 : 0, context.currentTime, .008);
    sound.setAttribute('aria-pressed', String(on));
    $('.sound b').textContent = on ? t('ON','ON','مفعّل','켜짐') : t('OFF','OFF','متوقف','꺼짐');
    if (on) effect('warp');
  } catch {
    sound.textContent = t('音效不可用', 'Audio unavailable', 'الصوت غير متاح', '효과음 사용 불가');
    sound.disabled = true;
  }
});
document.addEventListener('click', event => {
  if (event.target.closest('a,summary,input,button:not(.sound,.circle,.portal)')) effect();
});

const menu = $('#menu');
const header = $('header');
const links = all('nav a');
function setMenu(open) {
  menu.setAttribute('aria-expanded', String(open));
  header.classList.toggle('open', open);
}
menu.onclick = () => setMenu(!header.classList.contains('open'));
document.addEventListener('keydown', e => {
  if (e.key === 'Escape') setMenu(false);
});
document.addEventListener('click', e => {
  if (!menu.contains(e.target)) setMenu(false);
});
function highlight() {
  header.classList.toggle('scrolled', scrollY > 36);
  const bottom = scrollY + innerHeight >= document.documentElement.scrollHeight - 2;
  const active = bottom ? links.at(-1) : links.findLast(a => $(a.hash).getBoundingClientRect().top < innerHeight * .36);
  for (const a of links) {
    if (a === active) a.setAttribute('aria-current', 'location');
    else a.removeAttribute('aria-current');
  }
}
window.addEventListener('scroll', highlight, { passive:true });
window.addEventListener('resize', highlight);
highlight();
const languages = $('.languages');
function syncLanguages() {
  const active = $('nav [aria-current]')?.hash;
  const deployment = location.hash === '#deployment' && active === '#faq';
  const hash = deployment ? location.hash : active || location.hash;
  for (const link of all('.options a')) link.hash = hash === '#home' ? '' : hash;
}
languages.addEventListener('toggle', () => {
  if (languages.open) syncLanguages();
});
document.addEventListener('click', e => {
  if (!languages.contains(e.target) || e.target.closest('.options a')) languages.open = false;
});
document.addEventListener('focusin', e => {
  if (!languages.contains(e.target)) languages.open = false;
});
document.addEventListener('keydown', e => {
  if (e.key === 'Escape' && languages.open) {
    languages.open = false;
    $('.lang').focus();
  }
});
const dialog = $('dialog');
for (const button of all('[data-contact]')) button.onclick = () => dialog.showModal();
$('dialog button').onclick = () => dialog.close();
dialog.onclick = e => {
  const box = dialog.getBoundingClientRect();
  if (e.clientX < box.left || e.clientX > box.right || e.clientY < box.top || e.clientY > box.bottom) dialog.close();
};
function deploy() {
  if (location.hash === '#deployment') $('#deployment').open = true;
}
window.addEventListener('hashchange', deploy);
$('a[href="#deployment"]').onclick = () => { $('#deployment').open = true };
deploy();

// A scripted trace keeps the demo independent of commercial APIs and credentials.
const lab = $('.lab');
const output = $('output');
const send = $('#send');
const fail = $('#fail');
const [primary, backup] = all('.upstreams .node');
const wait = ms => new Promise(resolve => setTimeout(resolve, ms));
function resetTrace() {
  delete lab.dataset.step;
  primary.classList.remove('failed', 'selected');
  backup.classList.remove('selected');
  output.textContent = t('等待请求', 'Ready', 'بانتظار الطلب', '요청 대기 중');
}
fail.onchange = resetTrace;
async function simulate() {
  if (send.disabled) return;
  send.disabled = fail.disabled = true;
  resetTrace();
  const step = async (name, text) => {
    lab.dataset.step = name;
    output.textContent = text;
    effect();
    await wait(reduced.matches ? 350 : 1000);
  };
  await step('translate', 'POST /v1/messages → /v1/chat/completions');
  await step('primary', t('路由至 DeepSeek…', 'Routing to DeepSeek…', 'جارٍ توجيه الطلب إلى DeepSeek…', 'DeepSeek로 연결 중…'));
  if (fail.checked) {
    primary.classList.add('failed');
    await step('fallback', t('DeepSeek 503 · 切换至 Qwen…', 'DeepSeek 503 · Switching to Qwen…', 'خطأ 503 من DeepSeek · جارٍ التحويل إلى Qwen…', 'DeepSeek 503 · Qwen으로 전환 중…'));
  }
  const target = fail.checked ? backup : primary;
  target.classList.add('selected');
  lab.dataset.step = 'done';
  output.textContent = '200 OK · ' + target.firstChild.textContent + t(' → 已返回 Anthropic 格式响应',' → Anthropic response delivered',' → تم تسليم الرد بصيغة Anthropic',' → Anthropic 형식으로 응답 완료');
  send.disabled = fail.disabled = false;
  effect();
}
send.onclick = simulate;
$('.demo').addEventListener('click', () => setTimeout(simulate, reduced.matches ? 0 : 750));

const code = $('.code code');
const tabs = all('.tabs [aria-pressed]');
function example(anthropic) {
  tabs.forEach((tab, i) => tab.setAttribute('aria-pressed', String(i === anthropic)));
  $('.code .copy span').textContent = '';
  const headers = anthropic
    ? ['-H "x-api-key: $CROSSLINK_API_KEY"', '-H "anthropic-version: 2023-06-01"']
    : ['-H "Authorization: Bearer $CROSSLINK_API_KEY"'];
  const message = t('你好，CrossLink','Hello, CrossLink','مرحبًا يا CrossLink','안녕하세요, CrossLink');
  const command = [
    'curl http://localhost/v1/' + (anthropic ? 'messages' : 'chat/completions'),
    ...headers,
    '-H "Content-Type: application/json"',
    '--data-binary @- <<JSON'
  ].join(' \\\n  ');
  code.textContent = `${command}
{
  "model": "$CROSSLINK_MODEL",
  "max_tokens": 128,
  "messages": [
    {"role": "user", "content": "${message}"}
  ]
}
JSON`;
}
tabs.forEach((tab, i) => tab.onclick = () => example(i));
example(0);
for (const button of all('.copy')) {
  const snippet = button.closest('.command, .code').querySelector('code');
  const feedback = button.querySelector('span');
  let clearFeedback;
  button.onclick = async () => {
    try {
      await navigator.clipboard.writeText(snippet.textContent);
      feedback.textContent = t('已复制','Copied','تم النسخ','복사됨');
    } catch {
      getSelection().selectAllChildren(snippet);
      feedback.textContent = t('请手动复制','Copy manually','انسخ يدويًا','직접 복사');
    }
    clearTimeout(clearFeedback);
    clearFeedback = setTimeout(() => { feedback.textContent = '' }, 2400);
  };
}
