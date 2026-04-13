const apiRoot = "https://example.com";
const requestURL = new URL("/api/users", apiRoot);
const params = new URLSearchParams({ page: "1", q: term });

fetch(requestURL, { method: "POST", body: params });
fetch("/search?" + new URLSearchParams({ page: "1", q: term }));
window.open(new URL("/docs", apiRoot));