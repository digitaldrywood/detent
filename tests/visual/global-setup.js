const { startHostedHubController } = require("./hosted-hub");

module.exports = async function globalSetup() {
  if (process.env.DETENT_HOSTED_PREVIEW_CONTROLLER) {
    return async () => {};
  }
  const controller = await startHostedHubController();
  process.env.DETENT_HOSTED_PREVIEW_CONTROLLER = controller.url;
  process.env.DETENT_HOSTED_PREVIEW_CONTROLLER_LOG = controller.logPath;
  return async () => {
    await controller.stop();
  };
};
