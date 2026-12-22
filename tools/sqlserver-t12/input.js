const nyanInputSchema = {
    type: "object", properties: {ids: {type: "array", items: {type: "integer"}}},
    required: ["ids"], additionalProperties: false
};
const valid = Array.isArray(nyanAllParams.ids) && nyanAllParams.ids.every(Number.isSafeInteger);
({success: valid, status: valid ? 200 : 400});
