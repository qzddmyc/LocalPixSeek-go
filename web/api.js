'use strict';

/**
 * 后端 API 封装。
 *
 * 编码、索引、检索都已经搬到 Go 服务端，浏览器只负责界面。
 * 这里的方法签名与原来 js/core.js 的单例保持一致，界面层不用改动调用方式；
 * 只有建索引相关的两个方法变成了异步（要走一趟后端）。
 */

/** 描述与查询文字的长度上限，与 pixseek.TextMaxChars 对齐 */
const TEXT_MAX_CHARS = 512;

/** 解析响应；非 2xx 直接把服务端的中文错误抛给界面层。入参可以是 fetch 的 Promise，也可以是已拿到的 Response */
const readJSON = async (response) => {
  const res = await response;
  let payload = null;
  try {
    payload = await res.json();
  } catch {
    payload = null;
  }
  if (!res.ok) {
    throw new Error(payload?.error ?? `请求失败（HTTP ${res.status}）`);
  }
  return payload;
};

const getJSON = (url) => readJSON(fetch(url));

const postJSON = (url, body) =>
  readJSON(
    fetch(url, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify(body ?? {})
    })
  );

/** 留空 / undefined 的检索参数不下发，由后端取默认值 */
const appendParams = (form, { limit, minScore }) => {
  if (limit !== undefined) form.append('limit', String(limit));
  if (minScore !== undefined) form.append('minScore', String(minScore));
};

const api = {
  textEncoder: { maxChars: TEXT_MAX_CHARS },

  status: () => getJSON('/api/status'),

  images: () => getJSON('/api/images'),

  /** 上传一张图；name 只用作落盘候选名，真实扩展名由后端嗅探 */
  saveImage: ({ blob, name, description }) => {
    const form = new FormData();
    form.append('file', blob, name || 'image');
    if (description) form.append('description', description);
    return readJSON(fetch('/api/images', { method: 'POST', body: form }));
  },

  describeImage: ({ id, text }) => postJSON('/api/describe', { id, text }),

  deleteImage: ({ id }) =>
    readJSON(fetch(`/api/images/${encodeURIComponent(id)}`, { method: 'DELETE' })),

  /** 起后台建索引任务；已经跑着就直接返回当前进度 */
  startIndex: () => postJSON('/api/index', {}),

  /** 轮询进度，返回形状固定为 { job } */
  indexProgress: () => getJSON('/api/index/progress'),

  generateTestImage: (options) => postJSON('/api/generate', options),

  search: ({ blob, limit, minScore }) => {
    const form = new FormData();
    form.append('file', blob, blob.name || 'query');
    appendParams(form, { limit, minScore });
    return readJSON(fetch('/api/search', { method: 'POST', body: form }));
  },

  searchText: ({ text, limit, minScore }) =>
    postJSON('/api/search-text', { text, limit, minScore })
};

export default api;
