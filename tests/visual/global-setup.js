const { startHostedHubController } = require("./hosted-hub");
const { startEntryPreviewController } = require("./entry-preview");

module.exports = async function globalSetup() {
  const [hubController, entryController] = await Promise.all([
    process.env.DETENT_HOSTED_PREVIEW_CONTROLLER ? Promise.resolve(null) : startHostedHubController(),
    process.env.DETENT_ENTRY_PREVIEW_CONTROLLER ? Promise.resolve(null) : startEntryPreviewController(),
  ]);
  if (hubController) {
    process.env.DETENT_HOSTED_PREVIEW_CONTROLLER = hubController.url;
    process.env.DETENT_HOSTED_PREVIEW_CONTROLLER_LOG = hubController.logPath;
  }
  if (entryController) {
    process.env.DETENT_ENTRY_PREVIEW_CONTROLLER = entryController.url;
  }
  return async () => {
    await Promise.all([hubController?.stop(), entryController?.stop()]);
  };
};
