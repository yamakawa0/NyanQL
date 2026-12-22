const nyanAcceptedParams = {ids: [1]};
({rows: nyanRunSQL("./lookup.sql", {ids: nyanAllParams.ids})});
