const nyanOutputSchema = {
    type: "object", additionalProperties: false, required: ["rows"],
    properties: {rows: {type: "array", items: {
        type: "object", additionalProperties: false, required: ["id", "label"],
        properties: {id: {type: "integer"}, label: {type: "string"}}
    }}}
};
({success: true, status: 200});
