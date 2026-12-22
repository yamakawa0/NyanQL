const nyanOutputSchema = {type: "object", additionalProperties: false, required: ["rows"],
    properties: {rows: {type: ["array", "null"], items: {type: "object"}}}};
({success: true, status: 200});
