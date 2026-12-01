// Zentri.me display names, from ky-ui's brand.json. The server's app_name (an admin's workspace
// name, else this same product name) wins where it is known; KyMessages stays the code name.
import brand from './ky-ui/brand.json';

export const names = {
  chat: brand.products.kymessage.name,
  account: brand.products.kyidentity.name,
};
