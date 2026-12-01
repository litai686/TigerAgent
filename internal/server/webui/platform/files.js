export function pickFiles(accept, multiple) {
  return new Promise(function (resolve) {
    const input = document.createElement("input");
    input.type = "file";
    if (accept) input.accept = accept;
    input.multiple = !!multiple;
    input.style.display = "none";
    document.body.appendChild(input);
    let done = false;
    const finish = function (files) {
      if (done) return;
      done = true;
      try { input.remove(); } catch (_) {}
      resolve(files || []);
    };
    input.addEventListener("change", function () {
      finish(Array.from(input.files || []));
    });
    window.addEventListener("focus", function onFocus() {
      setTimeout(function () {
        window.removeEventListener("focus", onFocus);
        if (!input.files || input.files.length === 0) finish([]);
      }, 500);
    });
    input.click();
  });
}

export function readBase64(file) {
  return new Promise(function (resolve, reject) {
    const reader = new FileReader();
    reader.onload = function (e) {
      const url = String(e.target && e.target.result || "");
      resolve(url.split(",")[1] || "");
    };
    reader.onerror = function () { reject(new Error("读取文件失败")); };
    reader.readAsDataURL(file);
  });
}

export function uploadFile(workspaceId, dir, file, index, count, onProgress) {
  return new Promise(function (resolve, reject) {
    const url = "/v1/workspaces/" + encodeURIComponent(workspaceId) +
      "/files/upload?path=" + encodeURIComponent(dir || "") +
      "&name=" + encodeURIComponent(file.name);
    const xhr = new XMLHttpRequest();
    xhr.open("POST", url, true);
    xhr.setRequestHeader("X-Requested-With", "tigerAgent-web");
    xhr.setRequestHeader("Content-Type", "application/octet-stream");
    xhr.upload.onprogress = function (e) {
      if (onProgress) onProgress({ index, count, name: file.name, received: e.loaded, total: e.total });
    };
    xhr.onload = function () {
      if (xhr.status >= 200 && xhr.status < 300) {
        try { resolve(JSON.parse(xhr.responseText || "{}")); } catch (_) { resolve({}); }
      } else {
        reject(new Error("HTTP " + xhr.status + " POST " + url + ": " + xhr.responseText));
      }
    };
    xhr.onerror = function () { reject(new Error("上传失败: " + file.name)); };
    xhr.send(file);
  });
}

export function downloadWorkspaceFile(workspaceId, path) {
  const name = String(path || "").split(/[\\/]/).pop() || "download";
  const url = "/v1/workspaces/" + encodeURIComponent(workspaceId) +
    "/files/raw?path=" + encodeURIComponent(path || "");
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  try { a.remove(); } catch (_) {}
  return name;
}

export function downloadBlob(name, blob) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  try { a.remove(); } catch (_) {}
  setTimeout(function () { URL.revokeObjectURL(url); }, 1000);
  return name;
}
