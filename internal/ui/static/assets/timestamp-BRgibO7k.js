import{c as x,a as f,bz as u,f as c,bA as y,a5 as i}from"./index-TFWC0JDO.js";import{j as o}from"./vendor-react-CA_vFyjJ.js";/**
 * @license lucide-react v1.56.0 - ISC
 *
 * This source code is licensed under the ISC license.
 * See the LICENSE file in the root directory of this source tree.
 */const r={name:"circle-alert",size:24,node:[["circle",{cx:"12",cy:"12",r:"10",key:"1mglay"}],["line",{x1:"12",x2:"12",y1:"8",y2:"12",key:"1pkeuh"}],["line",{x1:"12",x2:"12.01",y1:"16",y2:"16",key:"4dfq90"}]],aliases:["alert-circle"]};r.node;const b=x(r);function j({value:e,relative:s=!1,nowMs:l,className:a}){const{locale:n}=f(),t=u(n,e);if(t==="--")return o.jsx("span",{className:c("tabular-nums",a),children:"--"});const m=s?y(n,e,l):t,d=i(e)>0?new Date(i(e)).toISOString():void 0;return o.jsx("time",{dateTime:d,title:t,className:c("tabular-nums",s&&"underline decoration-dotted underline-offset-2",a),children:m})}export{b as C,j as T};
