export function resolveRoute(text, models) {
  const [route, variant, extra] = text.split('#');
  const model = models.find(item => item.enabled && `${item.providerID}/${item.id}` === route);
  if (!model || extra !== undefined) throw new Error(`Unknown model ${text}; run /model alone to pick one`);
  if (variant !== undefined && !model.variants.some(item => item.id === variant)) {
    throw new Error(`${route} has no effort level "${variant}"`);
  }
  return {providerID: model.providerID, id: model.id, ...(variant ? {variant} : {})};
}
