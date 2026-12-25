(()=>{
"use strict";
const D=document,P=new DOMParser,S=new WeakMap,C=(e,s)=>e.target.closest(s),
W=(s,h)=>{
let p=P.parseFromString(h,"text/html"),o=1;
for(let k of s.split(",")){
k=k.trim();
let a=k&&D.querySelector(k),b=k&&p.querySelector(k);
a&&b?a.replaceWith(b):k&&(o=0);
}
return o;
};
D.addEventListener("input",e=>{
let f=!e.isComposing&&C(e,"input[type=search],input[name=q]")&&C(e,"form[data-live-search]");
if(!f)return;
let p=S.get(f)||{};
clearTimeout(p.t);p.c?.abort();
let x={t:setTimeout(async()=>{
let u=new URL(f.action,location.href);u.search="";
for(let[k,v]of new FormData(f))k!="page"&&v&&u.searchParams.append(k,v);
let c=x.c=new AbortController;
try{
let r=await fetch(u,{headers:{"X-HB-Live":"1"},signal:c.signal});
if(!r.ok||r.redirected)return;
W(f.dataset.liveSearch,await r.text());
history.replaceState(null,"",u);
}catch(q){if(q?.name!="AbortError")throw q}
},100)};
S.set(f,x);
});
D.addEventListener("submit",async e=>{
let f=C(e,"form[data-swap]");if(!f)return;
e.preventDefault();
try{
let r=await fetch(f.action,{method:f.method||"POST",body:new FormData(f,e.submitter),headers:{"X-HB-Swap":"1"}});
if(!r.ok)return f.submit();
W(f.dataset.swap,await r.text())||location.assign(r.url);
}catch{f.submit()}
});
D.addEventListener("click",e=>{
let b=C(e,"[data-copy]");if(!b||!navigator.clipboard)return;
let o=b.dataset.o||=b.textContent;
navigator.clipboard.writeText(b.dataset.copy).then(()=>{
b.textContent="Copied";
clearTimeout(b._t);
b._t=setTimeout(()=>b.textContent=o,1500);
},()=>{});
});
})();
