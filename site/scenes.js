'use strict';

const home = $('#home');
const world = $('.world');
const lands = all('.land');
const portal = $('.portal');
const directionSign = document.documentElement.dir === 'rtl' ? -1 : 1;
const scenes = [
  [$('.caption h2').textContent, $('.caption p').textContent, '106,198,255', .718, .442],
  [t('智能路由，按需分配流量','Route traffic on your terms','وجّه الطلبات حسب أولوياتك','필요에 맞춘 스마트 라우팅'),
   t('为同一模型配置多条上游线路，\n按权重、延迟或成本分配每一次请求。','Distribute requests across providers by weight, latency or cost.','وزّع الطلبات بين المزوّدين حسب الوزن أو زمن الاستجابة أو التكلفة.','가중치, 지연 시간 또는 비용을 기준으로 여러 제공업체에 요청을 분배하세요.'),
   '255,154,52', .758, .685],
  [t('线路切换，服务持续响应','Built for failover','مسار بديل عند تعطل الخدمة','장애 발생 시 자동 전환'),
   t('首选服务不可用时，网关自动尝试备用线路。\n应用继续使用同一个接口。','When a provider goes offline, CrossLink retries a backup through the same client interface.','عند تعطل المزوّد الأساسي، تحاول البوابة تلقائيًا استخدام مسار بديل دون تغيير واجهة التطبيق.','기본 경로에 장애가 발생하면 앱의 인터페이스를 바꾸지 않고 예비 경로로 자동 전환합니다.'),
   '113,255,201', .73, .52]
];
let scene = 0;
let busy = false;
let warpStart = -Infinity;
let pointerX = 0, pointerY = 0;
let hover = false;
const entrance = [{ opacity:0, transform:'translateY(12px)' },{ opacity:1, transform:'none' }];
async function change(direction) {
  if (busy) return;
  busy = true;
  const next = (scene + direction + scenes.length) % scenes.length;
  try {
    await lands[next].decode();
  } catch {
    busy = false;
    return;
  }
  const animate = !reduced.matches;
  effect('warp');
  if (animate) {
    warpStart = performance.now();
    world.animate([
      { scale:1, filter:'brightness(1)' },
      { scale:1.075, filter:'brightness(1.18)', offset:.24 },
      { scale:1.52, filter:'brightness(2.1)', offset:.42 },
      { scale:1.14, filter:'brightness(1.12)', offset:.63 },
      { scale:1, filter:'brightness(1)' }
    ], { duration:1200, easing:'linear' });
    $('.caption').animate([{opacity:1},{opacity:0}], { duration:310 });
    await wait(305);
  }
  lands[scene].classList.remove('active');
  scene = next;
  home.dataset.scene = scene;
  lands[scene].classList.add('active');
  $('#count').textContent = '0' + (scene + 1);
  $('.caption h2').textContent = scenes[scene][0];
  $('.caption p').textContent = scenes[scene][1];
  if (animate) {
    $('.caption').animate(entrance, { duration:600 });
    await wait(890);
  }
  busy = false;
}
$('#next').onclick = portal.onclick = () => change(1);
$('#prev').onclick = () => change(-1);
window.addEventListener('keydown', e => {
  if (scrollY > home.offsetHeight * .45 || dialog.open || e.altKey || e.metaKey || e.ctrlKey) return;
  if (e.key === 'ArrowLeft') change(-directionSign);
  if (e.key === 'ArrowRight') change(directionSign);
});
let swipe;
home.addEventListener('touchstart', e => { swipe = e.touches[0] }, {passive:true});
home.addEventListener('touchend', e => {
  if (!swipe) return;
  const dx = e.changedTouches[0].clientX - swipe.clientX;
  const dy = e.changedTouches[0].clientY - swipe.clientY;
  if (Math.abs(dx) > Math.max(55, Math.abs(dy)*2)) change(dx < 0 ? directionSign : -directionSign);
  swipe = null;
}, {passive:true});
home.onpointermove = e => {
  if (e.pointerType !== 'mouse') return;
  pointerX = directionSign * (e.clientX / innerWidth - .5);
  pointerY = e.clientY / innerHeight - .5;
};
home.onpointerleave = () => { pointerX = pointerY = 0 };
portal.onpointerenter = () => { hover = true };
portal.onpointerleave = () => { hover = false };

// Keep canvas work local to the visible scene and cap the backing resolution.
function renderer(canvas, paint) {
  const ctx = canvas.getContext('2d');
  let frame, visible = false, last = -100;
  let width, height;
  function tick(now) {
    if (now - last >= 1000/60 - 1 || reduced.matches) {
      ctx.clearRect(0, 0, width, height);
      paint(ctx, width, height, now);
      last = now;
    }
    if (!reduced.matches) frame = requestAnimationFrame(tick);
  }
  function restart() {
    cancelAnimationFrame(frame);
    if (visible && !document.hidden && width && height) frame = requestAnimationFrame(tick);
  }
  new ResizeObserver(([entry]) => {
    ({width, height} = entry.contentRect);
    const ratio = Math.min(devicePixelRatio, 2, 2100/width);
    canvas.width = width * ratio;
    canvas.height = height * ratio;
    ctx.setTransform(ratio, 0, 0, ratio, 0, 0);
    restart();
  }).observe(canvas);
  new IntersectionObserver(([entry]) => {
    visible = entry.isIntersecting;
    restart();
  }).observe(canvas);
  reduced.addEventListener('change', restart);
  document.addEventListener('visibilitychange', restart);
  return restart;
}
const tau = Math.PI * 2;
const dust = Array.from({length:660}, () => ({
  a:Math.random()*tau, distance:Math.random(), speed:.2+Math.random(), seed:Math.random()
}));
let x = 0, y = 0, focus = 0;
renderer($('.world canvas'), (ctx,w,h,now) => {
  if (reduced.matches) {
    world.style.transform = '';
    world.style.scale = '';
    return;
  }
  const time = now/1000;
  const [, , color, cx, cy] = scenes[scene];
  const warp = Math.sin(Math.max(0,Math.min(1,(now-warpStart)/1000))*Math.PI)**4;
  focus += ((hover ? 1 : 0) - focus)*.08;
  x += (pointerX - x)*.04;
  y += (pointerY - y)*.04;
  world.style.transform = 'translate('+(-x*12)+'px,'+(-y*10)+'px)';
  world.style.scale = 1.018 + .007*Math.sin(time*.42) + focus*.017 + Math.min(.16,scrollY/h*.25);
  ctx.save();
  ctx.globalCompositeOperation = 'lighter';
  ctx.translate(cx*w,cy*h);
  const radius = h*.291;
  function glow(px,py,size,power) {
    const g = ctx.createRadialGradient(px,py,0,px,py,size);
    g.addColorStop(0,'rgba('+color+','+power+')');
    g.addColorStop(1,'rgba('+color+',0)');
    ctx.fillStyle = g;
    ctx.fillRect(px-size,py-size,size*2,size*2);
  }
  glow(0,0,radius*1.15,.045 + .035*Math.sin(time) + .12*focus + .68*warp);
  if (scene === 0) {
    if (focus > .01) {
      glow(x*w*.42,y*h*.6,radius*.58,.16*focus);
      for (let i=0;i<8;i++) {
        const a = time*(.26+i*.07)+i*tau/8;
        ctx.beginPath();
        ctx.arc(0,0,radius*(.86+i*.014),a,a+1.2-i*.1);
        ctx.strokeStyle = 'rgba(150,220,255,' + (.24*focus) + ')';
        ctx.stroke();
      }
    }
    for (let i=0;i<3;i++) {
      const a = time*(.31+i*.12)+i*2;
      glow(radius*Math.cos(a),radius*.98*Math.sin(a),h*.133,.36);
    }
  } else {
    glow(0,0,radius*.75,.26+.15*Math.sin(time*1.8));
  }
  for (const p of dust) {
    // Project motes from a moving volume. During travel stretch them along their rays.
    const a = p.a+time*.025*p.speed;
    const z = (p.distance+time*.028*p.speed+warp*.18)%1;
    let dx = Math.cos(a)*h*.085;
    let dy = Math.sin(a)*h*.085;
    if (scene && !warp) {
      dx = (p.distance-.5)*h*1.25;
      dy = (.14-(p.seed+time*p.speed*.055)%1)*h;
    } else {
      dx /= (1.06-z);
      dy /= (1.06-z);
    }
    dx += x*z*48;
    dy += y*z*38;
    if (dy > h*(.78-cy) && !warp) continue;
    ctx.globalAlpha = (.52+.4*Math.sin(p.a*17+time*p.speed*2))*Math.sin(z*Math.PI)*(.75+.25*focus);
    const size = .4+p.seed*1.75;
    if (warp>.01) {
      ctx.strokeStyle = 'rgb('+color+')';
      ctx.lineWidth = size;
      ctx.beginPath();
      ctx.moveTo(dx,dy);
      ctx.lineTo(dx*(1+warp*.95),dy*(1+warp*.95));
      ctx.stroke();
    } else {
      ctx.fillStyle = p.seed>.68 ? 'white' : 'rgb('+color+')';
      ctx.fillRect(dx,dy,size,scene ? size*1.9 : size);
    }
  }
  ctx.restore();
});

// A rotating point cloud changes geometry with the selected capability.
const features = all('#features details');
let shape = 0;
const refresh = renderer($('.sculpture canvas'), (ctx,w,h,now) => {
  const time = reduced.matches ? .7 : now*.00028;
  const scale = Math.min(w*.31,h*.39);
  const angle = Math.sin(time)*.62;
  ctx.save();
  ctx.translate(w*.48,h*.5);
  ctx.fillStyle = '#9cdaff';
  for (let i=0;i<88;i++) {
    const u = tau*i/88;
    for (let j=0;j<46;j++) {
      const v = tau*j/46;
      let x,y,z;
      if (shape === 0) {
        const r = .83+.27*Math.cos(v);
        x = r*Math.cos(u);
        y = r*Math.sin(u);
        z = .46*Math.sin(2*u+time)+.27*Math.sin(v);
      } else if (shape === 1) {
        x = 2.8*(i/87-.5);
        y = (.12+x*x*.43)*Math.cos(v+u+time);
        z = (.12+x*x*.43)*Math.sin(v+u+time);
      } else if (shape === 2) {
        x = Math.cos(u)*Math.sin(v);
        y = Math.sin(u)*Math.sin(v);
        z = Math.cos(v);
      } else {
        x = 2.5*(i/87-.5);
        z = 2*(j/45-.5);
        y = Math.sin(u+time*3+z)*.4 + .31*Math.cos(v*1.4+u);
      }
      const depth = x*Math.sin(angle)+z*Math.cos(angle);
      const px = x*Math.cos(angle)-z*Math.sin(angle);
      const size = 1.55+depth*.66;
      ctx.globalAlpha = Math.min(.98,.51+depth*.33+.09*Math.sin(u*4+time*7));
      ctx.fillRect((px+.2*y)*scale,(y*.75+depth*.6)*scale,size,size);
    }
  }
  ctx.restore();
});
features.forEach((feature,index) => feature.addEventListener('toggle', () => {
  if (!feature.open) return;
  shape = index;
  refresh();
  if (!reduced.matches) $('.sculpture').animate(entrance,{duration:500});
}));
const reveal = new IntersectionObserver(entries => {
  for (const entry of entries) if (entry.isIntersecting) {
    if (!reduced.matches) entry.target.animate(entrance, { duration:720, easing:'ease-out' });
    reveal.unobserve(entry.target);
  }
});
all('.block').forEach(section => reveal.observe(section));
