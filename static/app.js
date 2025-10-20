const dropzone = document.getElementById("dropzone");
const fileInput = document.getElementById("fileInput");
const progressSection = document.getElementById("progressSection");
const fileNameEl = document.getElementById("fileName");
const progressLabel = document.getElementById("progressLabel");
const progressFill = document.getElementById("progressFill");
const linkSection = document.getElementById("linkSection");
const downloadLink = document.getElementById("downloadLink");
const copyButton = document.getElementById("copyButton");
const statusMessage = document.getElementById("statusMessage");
const linkHint = document.getElementById("linkHint");
const historyBody = document.getElementById("historyBody");
const historyStatus = document.getElementById("historyStatus");
const diskWarning = document.getElementById("diskWarning");
const completeStatus = document.getElementById("completeStatus");
const completeText = document.getElementById("completeText");

const appConfig = {
    baseURL: window.location.origin,
    historyEndpoint: "/api/history",
    historyStream: "/api/history/stream",
};

let historySource = null;
let currentReservation = null;
let currentUploadId = null;
const activeUploads = new Map();

init();

async function init() {
    initDragAndDrop();
    copyButton.addEventListener("click", copyDownloadLink);
    fileInput.addEventListener("change", event => {
        if (event.target.files && event.target.files.length > 0) {
            void handleFile(event.target.files[0]);
            event.target.value = "";
        }
    });

    window.addEventListener("beforeunload", () => {
        if (historySource) {
            historySource.close();
        }
        activeUploads.forEach(xhr => xhr.abort());
        activeUploads.clear();
    });

    try {
        await loadConfig();
    } catch (error) {
        console.warn("Unable to load config:", error);
    }

    try {
        await refreshHistory();
    } catch (error) {
        console.warn("Unable to load history:", error);
    }

    startHistoryStream();
}

function initDragAndDrop() {
    ["dragenter", "dragover"].forEach(eventName => {
        dropzone.addEventListener(eventName, event => {
            event.preventDefault();
            event.stopPropagation();
            dropzone.classList.add("dragover");
        });
    });

    ["dragleave", "dragend"].forEach(eventName => {
        dropzone.addEventListener(eventName, event => {
            event.preventDefault();
            event.stopPropagation();
            dropzone.classList.remove("dragover");
        });
    });

    dropzone.addEventListener("drop", event => {
        event.preventDefault();
        dropzone.classList.remove("dragover");

        if (event.dataTransfer?.files && event.dataTransfer.files.length > 0) {
            void handleFile(event.dataTransfer.files[0]);
        }
    });

    dropzone.addEventListener("click", () => fileInput.click());

    window.addEventListener("dragover", event => event.preventDefault());
    window.addEventListener("drop", event => event.preventDefault());
}

async function loadConfig() {
    const response = await fetch("/api/config", { cache: "no-store" });
    if (!response.ok) {
        throw new Error(`config request failed: ${response.status}`);
    }
    const data = await response.json();
    if (typeof data.publicBaseURL === "string" && data.publicBaseURL.length > 0) {
        appConfig.baseURL = data.publicBaseURL.replace(/\/$/, "");
    }
    if (typeof data.historyEndpoint === "string" && data.historyEndpoint.length > 0) {
        appConfig.historyEndpoint = data.historyEndpoint;
    }
    if (typeof data.historyStream === "string" && data.historyStream.length > 0) {
        appConfig.historyStream = data.historyStream;
    }
    if (data.disk) {
        applyDiskStatus(data.disk);
    }
}

async function refreshHistory() {
    const response = await fetch(appConfig.historyEndpoint, { cache: "no-store" });
    if (!response.ok) {
        throw new Error(`history request failed: ${response.status}`);
    }
    const payload = await response.json();
    if (Array.isArray(payload)) {
        renderHistory(payload);
        return;
    }
    if (payload && typeof payload === "object") {
        if (payload.disk) {
            applyDiskStatus(payload.disk);
        }
        if (Array.isArray(payload.history)) {
            renderHistory(payload.history);
        }
    }
}

function startHistoryStream() {
    if (!("EventSource" in window)) {
        historyStatus.textContent = "Polling";
        historyStatus.classList.add("offline");
        setInterval(refreshHistory, 10000);
        return;
    }

    if (historySource) {
        historySource.close();
    }

    historySource = new EventSource(appConfig.historyStream);
    setHistoryLiveState(true);

    historySource.onopen = () => {
        setHistoryLiveState(true);
    };

    historySource.addEventListener("history", event => {
        try {
            const payload = JSON.parse(event.data);
            if (Array.isArray(payload)) {
                renderHistory(payload);
                return;
            }
            if (payload && typeof payload === "object") {
                if (payload.disk) {
                    applyDiskStatus(payload.disk);
                }
                if (Array.isArray(payload.history)) {
                    renderHistory(payload.history);
                }
            }
        } catch (error) {
            console.warn("Invalid history payload", error);
        }
    });

    historySource.onerror = () => {
        setHistoryLiveState(false);
    };
}

async function handleFile(file) {
    if (!file) {
        return;
    }

    resetUI();
    fileNameEl.textContent = file.name;
    setStatus("Preparing upload…", "");
    showCompleteStatus(null);

    let reservation;
    try {
        reservation = await reserveUpload(file.name);
    } catch (error) {
        handleError(error.message || "Unable to prepare upload");
        return;
    }

    if (reservation.disk) {
        applyDiskStatus(reservation.disk);
    }

    const uploadId = reservation.uploadID || reservation.id || crypto.randomUUID?.() || `${Date.now()}`;
    currentReservation = reservation;
    currentUploadId = uploadId;

    const downloadURL = reservation.downloadURL ?? `${appConfig.baseURL}${reservation.downloadPath}`;
    const uploadTarget = reservation.uploadURL ?? `/upload/${encodeURIComponent(reservation.uploadID || "")}`;
    const uploadURL = uploadTarget.includes("?")
        ? `${uploadTarget}&filename=${encodeURIComponent(reservation.filename)}`
        : `${uploadTarget}?filename=${encodeURIComponent(reservation.filename)}`;

    fileNameEl.textContent = reservation.filename;
    linkHint.textContent = "Share this link right away — downloads stream in real time.";
    downloadLink.href = downloadURL;
    downloadLink.textContent = downloadURL;
    copyButton.disabled = false;
    linkSection.classList.remove("hidden");

    setStatus("Starting upload…", "");
    updateProgress(0, file.size > 0 ? file.size : undefined);

    const xhr = new XMLHttpRequest();
    activeUploads.set(uploadId, xhr);
    xhr.open("PUT", uploadURL, true);
    xhr.responseType = "json";

    xhr.upload.onprogress = event => {
        if (currentUploadId !== uploadId) {
            return;
        }
        if (!progressSection.classList.contains("hidden")) {
            updateProgress(event.loaded, event.lengthComputable ? event.total : undefined);
        }
    };

    xhr.onload = () => {
        activeUploads.delete(uploadId);
        if (xhr.status >= 200 && xhr.status < 300) {
            if (currentUploadId !== uploadId) {
                return;
            }
            updateProgress(file.size, file.size);
            const received = xhr.response?.bytesReceived ?? file.size;
            const finalPath = xhr.response?.downloadPath ?? reservation.downloadPath;
            const finalURL = xhr.response?.downloadURL ?? downloadURL;
            downloadLink.href = finalURL;
            downloadLink.textContent = finalURL;
            currentReservation = {
                ...reservation,
                downloadPath: finalPath,
                downloadURL: finalURL,
            };
            showCompleteStatus("Upload ready to share");
            setStatus(`Upload complete (${formatBytes(received)})`, "success");
        } else {
            const message = `Server error: ${xhr.statusText || xhr.status}`;
            if (currentUploadId === uploadId) {
                handleError(message);
            } else {
                setStatus(`${reservation.filename}: ${message}`, "error");
            }
        }
    };

    xhr.onerror = () => {
        activeUploads.delete(uploadId);
        if (currentUploadId === uploadId) {
            handleError("Unable to reach the server");
        } else {
            setStatus(`${reservation.filename}: upload failed`, "error");
        }
    };

    xhr.onabort = () => {
        activeUploads.delete(uploadId);
        if (currentUploadId === uploadId) {
            handleError("Upload cancelled");
        }
    };

    xhr.send(file);
}

async function reserveUpload(filename) {
    const response = await fetch("/api/uploads/reserve", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ filename }),
    });

    const text = await response.text();
    if (!response.ok) {
        const message = text || `Server error (${response.status})`;
        throw new Error(message);
    }

    try {
        return JSON.parse(text);
    } catch {
        throw new Error("Invalid response from server");
    }
}

function updateProgress(loaded, total) {
    progressSection.classList.remove("hidden");

    if (typeof total === "number" && total > 0) {
        const percent = Math.min(100, Math.round((loaded / total) * 100));
        progressFill.style.width = `${percent}%`;
        progressLabel.textContent = `${percent}% • ${formatBytes(loaded)} of ${formatBytes(total)}`;
    } else {
        progressFill.style.width = `15%`;
        progressLabel.textContent = `Uploaded ${formatBytes(loaded)}…`;
    }
}

function resetUI() {
    progressSection.classList.add("hidden");
    linkSection.classList.add("hidden");
    progressFill.style.width = "0%";
    progressLabel.textContent = "0%";
    downloadLink.textContent = "";
    downloadLink.removeAttribute("href");
    copyButton.disabled = true;
    copyButton.classList.remove("show-tooltip");
    delete copyButton.dataset.tooltipText;
    linkHint.textContent = "";
    currentReservation = null;
    currentUploadId = null;
    showCompleteStatus(null);
    setStatus("", "");
}

function copyDownloadLink() {
    const url = downloadLink.href;
    if (!url) {
        return;
    }

    copyButton.dataset.tooltipText = "Copied!";
    copyButton.classList.add("show-tooltip");
    copyText(url, "Link copied to clipboard");
    hideTooltipSoon(copyButton);
}

function fallbackCopyText(text, successMessage) {
    const textarea = document.createElement("textarea");
    textarea.value = text;
    textarea.setAttribute("readonly", "");
    textarea.style.position = "absolute";
    textarea.style.left = "-9999px";
    document.body.appendChild(textarea);
    textarea.select();
    try {
        document.execCommand("copy");
        if (successMessage) {
            setStatus(successMessage, "success");
        }
    } catch {
        setStatus("Could not copy the link", "error");
    } finally {
        document.body.removeChild(textarea);
    }
}

function copyText(text, successMessage) {
    if (navigator.clipboard?.writeText) {
        navigator.clipboard.writeText(text)
            .then(() => {
                if (successMessage) {
                    setStatus(successMessage, "success");
                }
            })
            .catch(() => fallbackCopyText(text, successMessage));
    } else {
        fallbackCopyText(text, successMessage);
    }
}

function hideTooltipSoon(element) {
    setTimeout(() => {
        element.classList.remove("show-tooltip");
        delete element.dataset.tooltipText;
    }, 1500);
}

function setStatus(message, type) {
    statusMessage.textContent = message;
    statusMessage.className = "status";
    if (type) {
        statusMessage.classList.add(type);
    }
}

function handleError(message) {
    setStatus(message, "error");
    progressFill.style.width = "0%";
    currentReservation = null;
    copyButton.disabled = true;
    showCompleteStatus(null);
}

function applyDiskStatus(info) {
    if (!info || typeof info.totalBytes !== "number" || info.totalBytes <= 0) {
        diskWarning.classList.add("hidden");
        diskWarning.textContent = "";
        return;
    }

    const totalBytes = Number(info.totalBytes);
    const freeBytesRaw = Number(info.freeBytes ?? 0);
    const effectiveFreeBytes = Number(info.effectiveFreeBytes ?? freeBytesRaw);
    const inProgressBytes = Number(info.inProgressBytes ?? 0);

    const freeFraction = typeof info.effectiveFreeFraction === "number"
        ? info.effectiveFreeFraction
        : (totalBytes > 0 ? effectiveFreeBytes / totalBytes : 0);

    if (Number.isFinite(freeFraction) && freeFraction < 0.1) {
        const percent = Math.max(0, Math.min(100, freeFraction * 100));
        const totalText = formatBytes(totalBytes);
        const freeText = formatBytes(effectiveFreeBytes);
        const progressText = inProgressBytes > 0 ? ` (includes ${formatBytes(inProgressBytes)} in-flight uploads)` : "";
        diskWarning.textContent = `Warning: low disk space (${percent.toFixed(1)}% free — ${freeText} of ${totalText}${progressText}). Uploads may fail.`;
        diskWarning.classList.remove("hidden");
    } else {
        diskWarning.classList.add("hidden");
        diskWarning.textContent = "";
    }
}

function showCompleteStatus(message) {
    if (!message) {
        completeStatus.classList.add("hidden");
        completeText.textContent = "";
        return;
    }

    completeText.textContent = message;
    completeStatus.classList.remove("hidden");
}

function setHistoryLiveState(isLive) {
    if (isLive) {
        historyStatus.textContent = "Live";
        historyStatus.classList.remove("offline");
    } else {
        historyStatus.textContent = "Reconnecting…";
        historyStatus.classList.add("offline");
    }
}

function renderHistory(entries) {
    historyBody.innerHTML = "";

    if (!Array.isArray(entries) || entries.length === 0) {
        const empty = document.createElement("p");
        empty.className = "history-empty";
        empty.textContent = "Waiting for uploads…";
        historyBody.appendChild(empty);
        return;
    }

    const table = document.createElement("table");
    table.className = "history-list";
    table.innerHTML = `
        <thead>
            <tr>
                <th>File</th>
                <th>Size</th>
                <th>Uploaded</th>
                <th>Copy</th>
            </tr>
        </thead>
        <tbody></tbody>
    `;

    const tbody = table.querySelector("tbody");
    entries.slice().reverse().forEach(entry => {
        const row = document.createElement("tr");
        const inProgress = Boolean(entry.inProgress);
        if (inProgress) {
            row.classList.add("history-row-progress");
        }

        const entryURL = entry.downloadURL || (entry.downloadPath ? `${appConfig.baseURL}${entry.downloadPath}` : "");

        const nameCell = document.createElement("td");
        nameCell.className = "history-filename";
        nameCell.title = entry.filename;

        const nameLink = document.createElement("a");
        nameLink.href = entryURL || "#";
        nameLink.textContent = entry.filename;
        nameLink.className = entryURL ? "history-name-link" : "history-name-link disabled-link";
        if (entryURL) {
            nameLink.target = "_blank";
            nameLink.rel = "noopener";
        } else {
            nameLink.tabIndex = -1;
        }
        nameCell.appendChild(nameLink);

        const sizeCell = document.createElement("td");
        sizeCell.textContent = inProgress && entry.size === 0 ? "—" : formatBytes(entry.size);

        const timeCell = document.createElement("td");
        timeCell.textContent = inProgress ? "Uploading…" : formatTimestamp(entry.createdAt);

        const linkCell = document.createElement("td");
        const copyBtn = document.createElement("button");
        copyBtn.type = "button";
        copyBtn.className = "copy-button history-copy";
        copyBtn.textContent = "Copy";
        copyBtn.disabled = !entryURL;
        copyBtn.dataset.tooltip = "";
        copyBtn.addEventListener("click", () => {
            if (!entryURL) {
                return;
            }
            copyBtn.dataset.tooltipText = "Copied!";
            copyBtn.classList.add("show-tooltip");
            copyText(entryURL, "Link copied to clipboard");
            hideTooltipSoon(copyBtn);
        });
        linkCell.appendChild(copyBtn);

        row.appendChild(nameCell);
        row.appendChild(sizeCell);
        row.appendChild(timeCell);
        row.appendChild(linkCell);
        tbody.appendChild(row);
    });

    historyBody.appendChild(table);
}

function formatBytes(bytes) {
    if (!Number.isFinite(bytes) || bytes < 0) {
        return "0 B";
    }

    const units = ["B", "KB", "MB", "GB", "TB"];
    let value = bytes;
    let unitIndex = 0;

    while (value >= 1024 && unitIndex < units.length - 1) {
        value /= 1024;
        unitIndex += 1;
    }

    const decimals = value < 10 && unitIndex > 0 ? 1 : 0;
    return `${value.toFixed(decimals)} ${units[unitIndex]}`;
}

function formatTimestamp(value) {
    const date = value ? new Date(value) : null;
    if (!date || Number.isNaN(date.getTime())) {
        return "—";
    }
    return date.toLocaleString();
}
