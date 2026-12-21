import { strictEqual } from "node:assert/strict";
import { test } from "node:test";
import { signUrl } from "./sign.ts";

test("signs a path with the advanced token formula", () => {
  // Expected token from the reference signer in BunnyWay/BunnyCDN.TokenAuthentication.
  strictEqual(
    signUrl(
      "https://private-files.b-cdn.net",
      "secret-key",
      "/invoices/inv-1042.pdf",
      1893456000,
    ),
    "https://private-files.b-cdn.net/invoices/inv-1042.pdf?token=HS256-SKSWWy_hR5Ezi3rWGyWydICpJPrGCAZMgi3PhAQ7FCc&expires=1893456000",
  );
});
