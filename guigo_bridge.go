// Copyright 2026 肖其顿 (XIAO QI DUN)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build (windows && amd64) || (linux && !android && (amd64 || arm64))

package guigo

import (
	"encoding/json"
	"strconv"
	"strings"
)

// bridgeScriptCore 为双平台共用的Promise调用桥与事件订阅主体，依赖外层提供transport、bridgeToken、dropEnabled与maxPending
const bridgeScriptCore = `(() => {
	let serial = 0;
	let closed = false;
	const pending = new Map();
	const listeners = new Map();
	const uploads = [];
	let uploadBytes = 0;
	let uploadCount = 0;
	const drain = () => {
		while (uploads.length) {
			const next = uploads[0];
			if (uploadCount >= 4 || uploadCount && uploadBytes + next.size > 32 * 1024 * 1024) break;
			uploads.shift();
			next.cleanup();
			if (next.signal?.aborted) { next.reject(next.signal.reason); continue; }
			uploadCount++;
			uploadBytes += next.size;
			next.resolve(() => { uploadCount--; uploadBytes -= next.size; drain(); });
		}
	};
	const reserve = (size, signal) => new Promise((resolve, reject) => {
		const abort = () => {
			const index = uploads.indexOf(item);
			if (index < 0) return;
			uploads.splice(index, 1);
			item.cleanup();
			reject(signal.reason);
			drain();
		};
		const item = {size, signal, resolve, reject, cleanup:() => signal?.removeEventListener("abort", abort)};
		uploads.push(item);
		signal?.addEventListener("abort", abort, {once:true});
		if (signal?.aborted) abort();
		else drain();
	});
	const packet = args => {
		const parts = [];
		const bodies = [];
		const seen = new Set();
		const visit = (value, path, converted = false) => {
			if (value instanceof Blob || value instanceof ArrayBuffer || ArrayBuffer.isView(value)) {
				const body = value instanceof Blob ? value : ArrayBuffer.isView(value) ? new Uint8Array(value.buffer, value.byteOffset, value.byteLength) : new Uint8Array(value);
				parts.push({path, size:body.size ?? body.byteLength});
				bodies.push(body);
				return null;
			}
			if (!value || typeof value !== "object") return value;
			if (!converted && typeof value.toJSON === "function") return visit(value.toJSON(), path, true);
			if (seen.has(value)) throw new TypeError("cyclic arguments");
			seen.add(value);
			let result;
			if (Array.isArray(value)) result = value.map((item, index) => visit(item, [...path, String(index)]));
			else {
				result = Object.create(null);
				for (const [key, item] of Object.entries(value)) result[key] = visit(item, [...path, key]);
			}
			seen.delete(value);
			return result;
		};
		const value = visit(args, []);
		if (!parts.length) return {args:value};
		const header = new TextEncoder().encode(JSON.stringify({args:value, parts}));
		if (header.length > 4 * 1024 * 1024) throw new RangeError("binary header too large");
		const prefix = new Uint8Array(4);
		new DataView(prefix.buffer).setUint32(0, header.length, true);
		const size = 4 + header.length + parts.reduce((total, part) => total + part.size, 0);
		if (size > 128 * 1024 * 1024) throw new RangeError("binary payload too large");
		return {parts:[prefix, header, ...bodies], size};
	};
	const cancel = id => {
		try { transport.postMessage({type:"cancel", id}); }
		catch {}
	};
	const settle = message => {
		const call = pending.get(message.id);
		if (!call) return;
		pending.delete(message.id);
		call.cleanup();
		if (message.error) {
			const error = new Error(message.error);
			error.name = message.errorName || "Error";
			if (message.code) error.code = message.code;
			call.reject(error);
			return;
		}
		if (message.ack) {
			try {
				transport.postMessage({type:"accept", id:message.id});
			} catch (error) {
				cancel(message.id);
				call.reject(error);
				return;
			}
		}
		call.resolve(message.value);
	};
	transport.addEventListener("message", event => {
		const message = event.data;
		if (!message || typeof message !== "object") return;
		if (message.type === "reply") settle(message);
		if (message.type === "upload") pending.get(message.id)?.upload();
		if (message.type === "event") {
			for (const listener of [...(listeners.get(message.name) || [])]) {
				try {
					listener(message.value);
				} catch (error) {
					reportError(error);
				}
			}
		}
	});
	Object.defineProperty(window, "guigo", {
		value: Object.freeze({
			async call(name, args = null, options = {}) {
				if (closed) throw new Error("document closed");
				if (typeof name !== "string" || !name) throw new TypeError("method must be a non-empty string");
				const signal = options?.signal;
				signal?.throwIfAborted();
				if (pending.size + uploads.length >= maxPending) throw new Error("too many pending calls");
				const data = packet(args);
				let release;
				if (data.parts) release = await reserve(data.size, signal);
				try {
					if (closed) throw new Error("document closed");
					const body = data.parts ? new Blob(data.parts) : null;
					return await new Promise((resolve, reject) => {
						const id = String(++serial);
						const abort = () => {
							const call = pending.get(id);
							if (!call) return;
							cancel(id);
							pending.delete(id);
							call.cleanup();
							reject(signal.reason);
						};
						const cleanup = () => signal?.removeEventListener("abort", abort);
						const upload = async () => {
							try {
								const response = await transport.fetch("/__guigo/call", {method:"POST", body:transport.body ? await transport.body(body) : body, signal, headers:{"X-Guigo-Length":String(data.size), "X-Guigo-Token":bridgeToken, "X-Guigo-Id":id, "X-Guigo-Name":encodeURIComponent(name)}});
								if (!response.ok) throw new Error("binary call failed");
								settle(await response.json());
							} catch (error) {
								if (!pending.has(id)) return;
								cancel(id);
								pending.delete(id);
								cleanup();
								reject(error);
							}
						};
						pending.set(id, {resolve, reject, cleanup, upload});
						signal?.addEventListener("abort", abort, {once:true});
						if (signal?.aborted) { abort(); return; }
						if (body) { upload(); return; }
						try {
							transport.postMessage({type:"call", id, name, args:data.args});
						} catch (error) {
							pending.delete(id);
							cleanup();
							reject(error);
						}
					});
				} finally { release?.(); }
			},
			async callRaw(name, args = null, options = {}) {
				if (closed) throw new Error("document closed");
				if (typeof name !== "string" || !name) throw new TypeError("method must be a non-empty string");
				const signal = options?.signal;
				signal?.throwIfAborted();
				if (pending.size + uploads.length >= maxPending) throw new Error("too many pending calls");
				const data = packet(args);
				let release;
				if (data.parts) release = await reserve(data.size, signal);
				try {
					if (closed) throw new Error("document closed");
					const id = String(++serial);
					const headers = {"X-Guigo-Token":bridgeToken, "X-Guigo-Id":id, "X-Guigo-Name":encodeURIComponent(name), "X-Guigo-Raw":"1"};
					let body;
					if (data.parts) {
						headers["X-Guigo-Length"] = String(data.size);
						const blob = new Blob(data.parts);
						body = transport.body ? await transport.body(blob) : blob;
					} else {
						headers["X-Guigo-Format"] = "json";
						if (data.args !== null && data.args !== undefined) {
							headers["Content-Type"] = "application/json";
							body = JSON.stringify(data.args);
						}
					}
					if (closed) throw new Error("document closed");
					signal?.throwIfAborted();
					const controller = new AbortController();
					const abort = () => {
						cancel(id);
						controller.abort(signal.reason);
					};
					const cleanup = () => {
						pending.delete(id);
						signal?.removeEventListener("abort", abort);
					};
					pending.set(id, {cleanup, reject:reason => controller.abort(reason)});
					signal?.addEventListener("abort", abort, {once:true});
					try {
						const response = await transport.fetch("/__guigo/call", {method:"POST", headers, body, signal:controller.signal});
						cleanup();
						if (!response.ok) {
							let failure;
							if (response.headers.get("X-Guigo-Error") === "1") {
								try { failure = await response.json(); } catch {}
							}
							const error = new Error(failure?.error || "raw call failed");
							error.name = failure?.errorName || "Error";
							if (failure?.code) error.code = failure.code;
							throw error;
						}
						return response;
					} catch (error) {
						const active = pending.has(id);
						cleanup();
						if (signal?.aborted) throw signal.reason;
						if (closed) throw new Error("document closed");
						if (active) cancel(id);
						throw error;
					}
				} finally { release?.(); }
			},
			on(name, listener) {
				if (typeof name !== "string" || !name) throw new TypeError("event must be a non-empty string");
				if (typeof listener !== "function") throw new TypeError("listener must be a function");
				let set = listeners.get(name);
				if (!set) listeners.set(name, set = new Set());
				set.add(listener);
				return () => {
					set.delete(listener);
					if (!set.size) listeners.delete(name);
				};
			}
		}),
		writable: false,
		configurable: false,
	});
	addEventListener("pagehide", () => {
		closed = true;
		for (const call of pending.values()) { call.cleanup(); call.reject(new Error("document closed")); }
		pending.clear();
		for (const call of uploads.splice(0)) { call.cleanup(); call.reject(new Error("document closed")); }
	});
	if (dropEnabled && transport.postMessageWithAdditionalObjects) {
		addEventListener("dragover", event => {
			if (event.dataTransfer && Array.from(event.dataTransfer.types).includes("Files")) event.preventDefault();
		});
		addEventListener("drop", event => {
			const files = Array.from(event.dataTransfer?.files || []);
			if (files.length) {
				event.preventDefault();
				transport.postMessageWithAdditionalObjects({type:"drop"}, files);
			}
		});
	}
})();`

// parsedResourceOrigin 预解析当前平台的宿主来源以加速高频同源判定
var parsedResourceOrigin = parseOrigin(resourceOrigin)

// bridgeScript 拼接平台适配语句、挂起调用上限与共用调用桥主体
// 入参: maxPending 挂起调用上限, lines 外层初始化语句
// 返回: string 完整文档初始化脚本
func bridgeScript(maxPending int, lines ...string) string {
	if maxPending < 128 {
		maxPending = 128
	}
	parts := make([]string, 0, len(lines)+4)
	parts = append(parts, `(() => {`)
	parts = append(parts, lines...)
	parts = append(parts, `const maxPending = `+strconv.Itoa(maxPending)+`;`, bridgeScriptCore, `})();`)
	return strings.Join(parts, "\n")
}

// bridgeScriptQuoted 编码桥接凭据为JavaScript字符串字面量
// 入参: token 凭据文本
// 返回: string JSON字符串字面量
func bridgeScriptQuoted(token string) string {
	data, _ := json.Marshal(token)
	return string(data)
}

// localURL 判断请求是否属于宿主来源
// 入参: raw 资源地址
// 返回: bool 是否属于宿主来源
func localURL(raw string) bool {
	return parsedResourceOrigin.match(raw)
}

// resourceURL 构造宿主资源地址
// 入参: path 资源路径
// 返回: string 宿主资源地址
func resourceURL(path string) string {
	return resourceAddress(resourceOrigin, path)
}
