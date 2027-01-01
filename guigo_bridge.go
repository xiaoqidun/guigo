// Copyright 2026-2027 肖其顿 (XIAO QI DUN)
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

// bridgeScriptCore 为双平台共用的Promise调用桥与事件订阅主体，依赖外层提供transport、bridgeToken、dropEnabled、maxPending、maxDirectPending与directCalls
const bridgeScriptCore = `(() => {
	let serial = 0;
	let closed = false;
	const pending = new Map();
	const listeners = new Map();
	const uploads = [];
	const hasOwn = Object.prototype.hasOwnProperty;
	const textEncoder = new TextEncoder();
	const responseProto = typeof Response === "function" ? Response.prototype : null;
	const responseBodyGetter = responseProto ? Object.getOwnPropertyDescriptor(responseProto, "body")?.get || null : null;
	const responseArrayBuffer = responseProto?.arrayBuffer;
	const responseText = responseProto?.text;
	const responseJson = responseProto?.json;
	const responseBlob = responseProto?.blob;
	const responseBytes = responseProto?.bytes;
	const responseFormData = responseProto?.formData;
	const responseClone = responseProto?.clone;
	const makeBranchDone = state => {
		let settled = false;
		return () => {
			if (settled) return;
			settled = true;
			if (--state.refs === 0) state.dispose();
		};
	};
	const wrapStreamIter = (iter, done) => {
		if (!iter || typeof iter.next !== "function") return iter;
		const next = iter.next;
		iter.next = function(...iterArgs) {
			return Promise.resolve(next.apply(this, iterArgs)).then(res => {
				if (res?.done) done();
				return res;
			}, err => {
				done();
				throw err;
			});
		};
		for (const key of ["return", "throw"]) {
			const fn = iter[key];
			if (typeof fn === "function") {
				iter[key] = function(...iterArgs) {
					try {
						return Promise.resolve(fn.apply(this, iterArgs)).finally(done);
					} catch (err) {
						done();
						throw err;
					}
				};
			}
		}
		return iter;
	};
	const trackStream = (stream, state, done) => {
		if (!stream) {
			done();
			return stream;
		}
		const getReader = stream.getReader;
		if (typeof getReader === "function") {
			stream.getReader = function(...callArgs) {
				const reader = getReader.apply(this, callArgs);
				const closedPromise = reader.closed;
				let released = false;
				let cancelled = false;
				const cancelReader = reader.cancel;
				if (typeof cancelReader === "function") {
					reader.cancel = function(...cancelArgs) {
						if (released) return cancelReader.apply(this, cancelArgs);
						cancelled = true;
						try {
							return Promise.resolve(cancelReader.apply(this, cancelArgs)).finally(done);
						} catch (err) {
							done();
							throw err;
						}
					};
				}
				const releaseLock = reader.releaseLock;
				if (typeof releaseLock === "function") {
					reader.releaseLock = function(...lockArgs) {
						const ret = releaseLock.apply(this, lockArgs);
						if (!cancelled && this.closed === closedPromise) released = true;
						return ret;
					};
				}
				Promise.resolve(closedPromise).then(done, () => {
					if (!released || cancelled) done();
				});
				return reader;
			};
		}
		const cancelStream = stream.cancel;
		if (typeof cancelStream === "function") {
			stream.cancel = function(...callArgs) {
				if (this.locked) return cancelStream.apply(this, callArgs);
				try {
					return Promise.resolve(cancelStream.apply(this, callArgs)).finally(done);
				} catch (err) {
					done();
					throw err;
				}
			};
		}
		const pipeTo = stream.pipeTo;
		if (typeof pipeTo === "function") {
			stream.pipeTo = function(...callArgs) {
				if (this.locked) return pipeTo.apply(this, callArgs);
				try {
					return Promise.resolve(pipeTo.apply(this, callArgs)).finally(done);
				} catch (err) {
					done();
					throw err;
				}
			};
		}
		const pipeThrough = stream.pipeThrough;
		if (typeof pipeThrough === "function") {
			stream.pipeThrough = function(...callArgs) {
				return trackStream(pipeThrough.apply(this, callArgs), state, done);
			};
		}
		const tee = stream.tee;
		if (typeof tee === "function") {
			stream.tee = function(...callArgs) {
				const branches = tee.apply(this, callArgs);
				const d0 = makeBranchDone(state);
				const d1 = makeBranchDone(state);
				state.refs += 2;
				done();
				return [trackStream(branches[0], state, d0), trackStream(branches[1], state, d1)];
			};
		}
		const values = stream.values;
		if (typeof values === "function") {
			stream.values = function(...callArgs) {
				return wrapStreamIter(values.apply(this, callArgs), done);
			};
		}
		const asyncIter = stream[Symbol.asyncIterator];
		if (typeof asyncIter === "function") {
			stream[Symbol.asyncIterator] = function(...callArgs) {
				return wrapStreamIter(asyncIter.apply(this, callArgs), done);
			};
		}
		return stream;
	};
	class RawResponse {
		constructor(raw, state) {
			this._r = raw;
			this._s = state;
			this._b = null;
			this._br = false;
			this._d = false;
		}
		get ok() { return this._r.ok; }
		get status() { return this._r.status; }
		get statusText() { return this._r.statusText; }
		get headers() { return this._r.headers; }
		get type() { return this._r.type; }
		get url() { return this._r.url; }
		get redirected() { return this._r.redirected; }
		get bodyUsed() { return this._r.bodyUsed; }
		get body() {
			if (!this._br) {
				this._br = true;
				const stream = responseBodyGetter ? responseBodyGetter.call(this._r) : this._r.body;
				this._b = trackStream(stream, this._s, () => this._release());
			}
			return this._b;
		}
		get [Symbol.toStringTag]() { return "Response"; }
		_release() {
			if (this._d) return;
			this._d = true;
			if (--this._s.refs === 0) this._s.dispose();
		}
		_consume(fn) {
			const target = this._r;
			if (target.bodyUsed || (this._br && this._b?.locked)) return fn.call(target);
			try {
				return Promise.resolve(fn.call(target)).finally(() => this._release());
			} catch (err) {
				this._release();
				throw err;
			}
		}
		arrayBuffer() { return this._consume(responseArrayBuffer || this._r.arrayBuffer); }
		text() { return this._consume(responseText || this._r.text); }
		json() { return this._consume(responseJson || this._r.json); }
		blob() { return this._consume(responseBlob || this._r.blob); }
		formData() { return this._consume(responseFormData || this._r.formData); }
		clone() {
			const cloned = (responseClone || this._r.clone).call(this._r);
			this._br = false;
			this._b = null;
			this._s.refs++;
			return new RawResponse(cloned, this._s);
		}
	}
	if (typeof responseBytes === "function") {
		RawResponse.prototype.bytes = function() {
			return this._consume(responseBytes);
		};
	}
	const pendingLimit = name => directCalls?.has(name) ? maxPending + maxDirectPending : maxPending;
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
		if (!args || typeof args !== "object") return {args};
		const parts = [];
		const bodies = [];
		const seen = new Set();
		const path = [];
		let hasBlob = false;
		const visit = (value, converted = false) => {
			if (value instanceof Blob || value instanceof ArrayBuffer || ArrayBuffer.isView(value)) {
				const isBlob = value instanceof Blob;
				if (isBlob) hasBlob = true;
				const body = isBlob ? value : ArrayBuffer.isView(value) ? new Uint8Array(value.buffer, value.byteOffset, value.byteLength) : new Uint8Array(value);
				parts.push({path:path.slice(), size:body.size ?? body.byteLength});
				bodies.push(body);
				return null;
			}
			if (!value || typeof value !== "object") return value;
			if (!converted && typeof value.toJSON === "function") return visit(value.toJSON(), true);
			if (seen.has(value)) throw new TypeError("cyclic arguments");
			seen.add(value);
			let result = value;
			if (Array.isArray(value)) {
				for (let i = 0; i < value.length; i++) {
					const item = value[i];
					path.push(String(i));
					const next = visit(item);
					path.pop();
					if (!Object.is(next, item)) {
						if (result === value) result = value.slice();
						result[i] = next;
					}
				}
			} else {
				let copied = false;
				for (const key in value) {
					if (!hasOwn.call(value, key)) continue;
					const item = value[key];
					path.push(key);
					const next = visit(item);
					path.pop();
					if (copied) {
						result[key] = next;
					} else if (!Object.is(next, item)) {
						result = Object.create(null);
						for (const prev in value) {
							if (!hasOwn.call(value, prev)) continue;
							if (prev === key) break;
							result[prev] = value[prev];
						}
						result[key] = next;
						copied = true;
					}
				}
			}
			seen.delete(value);
			return result;
		};
		const value = visit(args);
		if (!parts.length) return {args:value};
		const header = textEncoder.encode(JSON.stringify({args:value, parts}));
		if (header.length > 0xffffffff) throw new RangeError("binary header too large");
		const size = 4 + header.length + parts.reduce((total, part) => total + part.size, 0);
		if (!hasBlob && size <= 65536) {
			const frame = new Uint8Array(size);
			new DataView(frame.buffer).setUint32(0, header.length, true);
			frame.set(header, 4);
			let offset = 4 + header.length;
			for (const item of bodies) {
				frame.set(item, offset);
				offset += item.byteLength;
			}
			return {parts:[frame], size};
		}
		const prefix = new Uint8Array(4);
		new DataView(prefix.buffer).setUint32(0, header.length, true);
		return {parts:[prefix, header, ...bodies], size};
	};
	const cancel = id => {
		try { transport.postMessage({type:"cancel", id}); }
		catch {}
	};
	const dispatchEvent = (name, value) => {
		const set = listeners.get(name);
		if (!set || !set.size) return;
		for (const listener of [...set]) {
			try {
				listener(value);
			} catch (error) {
				reportError(error);
			}
		}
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
		else if (message.type === "replies" && Array.isArray(message.items)) {
			for (const item of message.items) {
				if (item && typeof item === "object") settle(item);
			}
		}
		else if (message.type === "upload") pending.get(message.id)?.upload();
		else if (message.type === "event") dispatchEvent(message.name, message.value);
		else if (message.type === "events" && Array.isArray(message.items)) {
			for (const item of message.items) {
				if (item && typeof item.name === "string") dispatchEvent(item.name, item.value);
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
				if (pending.size + uploads.length >= pendingLimit(name)) throw new Error("too many pending calls");
				const data = packet(args);
				let release;
				if (data.parts) release = await reserve(data.size, signal);
				try {
					if (closed) throw new Error("document closed");
					const body = data.parts ? (data.parts.length === 1 && !(data.parts[0] instanceof Blob) ? data.parts[0] : new Blob(data.parts)) : null;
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
								const payload = body instanceof Blob && transport.body ? await transport.body(body) : body;
								const response = await transport.fetch("/__guigo/call", {method:"POST", body:payload, signal, headers:{"X-Guigo-Length":String(data.size), "X-Guigo-Token":bridgeToken, "X-Guigo-Id":id, "X-Guigo-Name":encodeURIComponent(name)}});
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
				if (pending.size + uploads.length >= pendingLimit(name)) throw new Error("too many pending calls");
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
						if (data.parts.length === 1 && !(data.parts[0] instanceof Blob)) {
							body = data.parts[0];
						} else {
							const blob = new Blob(data.parts);
							body = transport.body ? await transport.body(blob) : blob;
						}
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
					let awaitingHead = true;
					let disposed = false;
					const unbind = () => signal?.removeEventListener("abort", abort);
					const dispose = () => {
						if (disposed) return;
						disposed = true;
						awaitingHead = false;
						pending.delete(id);
						unbind();
					};
					const abort = () => {
						const sendCancel = awaitingHead;
						dispose();
						if (sendCancel) cancel(id);
						controller.abort(signal.reason);
					};
					pending.set(id, {cleanup:dispose, reject:reason => { cancel(id); controller.abort(reason); }});
					signal?.addEventListener("abort", abort, {once:true});
					try {
						const response = await transport.fetch("/__guigo/call", {method:"POST", headers, body, signal:controller.signal});
						if (!response.ok) {
							let failure;
							if (response.headers.get("X-Guigo-Error") === "1") {
								try { failure = await response.json(); } catch {}
							}
							dispose();
							const error = new Error(failure?.error || "raw call failed");
							error.name = failure?.errorName || "Error";
							if (failure?.code) error.code = failure.code;
							throw error;
						}
						if (signal?.aborted) {
							abort();
							throw signal.reason;
						}
						awaitingHead = false;
						pending.delete(id);
						if (!signal) return response;
						if (response.status === 204 || response.status === 205 || response.status === 304) {
							dispose();
							return response;
						}
						return new RawResponse(response, {refs:1, dispose});
					} catch (error) {
						const sendCancel = awaitingHead;
						dispose();
						if (signal?.aborted) throw signal.reason;
						if (closed) throw new Error("document closed");
						if (sendCancel) cancel(id);
						throw error;
					}
				} finally { release?.(); }
			},
			notify(name, args = null) {
				if (typeof name !== "string" || !name) throw new TypeError("notify name must be a non-empty string");
				if (closed) return;
				transport.postMessage({type:"notify", name, args});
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

// bridgeScript 拼接平台适配语句、挂起调用上限、直通白名单与共用调用桥主体
// 入参: maxPending 挂起调用上限, directCalls 享有独立待处理余量的直通调用名, lines 外层初始化语句
// 返回: string 完整文档初始化脚本
func bridgeScript(maxPending int, directCalls []string, lines ...string) string {
	if maxPending < 128 {
		maxPending = 128
	}
	directExpr := "null"
	if len(directCalls) > 0 {
		filtered := make([]string, 0, len(directCalls))
		for _, name := range directCalls {
			if name != "" {
				filtered = append(filtered, name)
			}
		}
		if len(filtered) > 0 {
			data, _ := json.Marshal(filtered)
			directExpr = "new Set(" + string(data) + ")"
		}
	}
	parts := make([]string, 0, len(lines)+6)
	parts = append(parts, `(() => {`)
	parts = append(parts, lines...)
	parts = append(parts,
		`const maxPending = `+strconv.Itoa(maxPending)+`;`,
		`const maxDirectPending = `+strconv.Itoa(maxDirectPending)+`;`,
		`const directCalls = `+directExpr+`;`,
		bridgeScriptCore,
		`})();`,
	)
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
