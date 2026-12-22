const nyanInputSchema = {
    type: "object", additionalProperties: false, required: ["route","op","input"],
    properties: {route:{type:"string"}, op:{type:"string"}, input:{type:"object"}}
};
({success: true, status: 200});
