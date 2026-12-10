// BIGINT と DECIMAL(38,18) の公開入力。桁列を数値に変換せず比較する。
function validPreciseValues(id, amount) {
  if (typeof id !== "string" || id.length > 20 || !/^-?(0|[1-9][0-9]*)$/.test(id)) return false;
  const negative = id.startsWith("-");
  const digits = negative ? id.slice(1) : id;
  const limit = negative ? "9223372036854775808" : "9223372036854775807";
  if (digits.length > limit.length || (digits.length === limit.length && digits > limit)) return false;

  // 整数部20桁以下、小数部は省略可。指定した場合は1〜18桁。
  return typeof amount === "string" && amount.length <= 40 &&
    /^-?(0|[1-9][0-9]{0,19})(\.[0-9]{1,18})?$/.test(amount);
}

validPreciseValues(nyanAllParams.id, nyanAllParams.amount)
  ? ({success: true, status: 200, error: null})
  : ({success: false, status: 400, error: "id または amount の書式・範囲が不正です"});
