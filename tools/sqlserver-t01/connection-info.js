const rows = nyanRunSQL("./connection-info.sql", {});
// 同じJSトランザクションで自セッションを観測する。
const encryption = rows.length === 1 && rows[0].can_view_connections === 1
    ? nyanRunSQL("./encryption.sql", {}) : null;
({rows, encryption});
