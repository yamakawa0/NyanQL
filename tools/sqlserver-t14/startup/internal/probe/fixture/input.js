const nyanInputSchema = {
    type: "object", additionalProperties: false, required: ["label", "optional"],
    properties: {label: {type: "string"}, optional: {type: ["string", "null"]}}
};
({success: true, status: 200});
