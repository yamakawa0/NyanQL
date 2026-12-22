const nyanInputSchema = {
    type: "object", required: ["target", "args"], additionalProperties: false,
    properties: {target: {type: "string"}, args: {type: "object"}}
};
({success: true, status: 200});
